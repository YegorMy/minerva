package ownergists

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aluna/minerva"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	"aluna/minerva/runner/openaicompat"
)

// Only transport is synthetic. Plan selection, captures, money, support checks,
// canonical Remember and restart/replay all use real SQLite/filesystem stores.
type batchServer struct {
	mu                                          sync.Mutex
	server                                      *httptest.Server
	files                                       map[string][]byte
	batches                                     []openaicompat.Batch
	uploads, creates                            int
	loseCreate, breakDownload, invalid, missing bool
}

func newBatchServer(t *testing.T) *batchServer {
	f := &batchServer{files: map[string][]byte{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}
func (f *batchServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/files":
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "fixture", 400)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "fixture", 400)
			return
		}
		defer file.Close()
		raw, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, "fixture", 400)
			return
		}
		f.uploads++
		id := fmt.Sprintf("file_in_%d", f.uploads)
		f.files[id] = raw
		json.NewEncoder(w).Encode(map[string]string{"id": id})
	case r.Method == "POST" && r.URL.Path == "/v1/batches":
		var req struct {
			File     string            `json:"input_file_id"`
			Metadata map[string]string `json:"metadata"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "fixture", 400)
			return
		}
		f.creates++
		b := openaicompat.Batch{ID: fmt.Sprintf("batch_%d", f.creates), InputFileID: req.File, Endpoint: openaicompat.BatchEndpoint, Status: "completed", OutputFileID: fmt.Sprintf("file_out_%d", f.creates), Metadata: req.Metadata}
		var out bytes.Buffer
		scan := bufio.NewScanner(bytes.NewReader(f.files[req.File]))
		scan.Buffer(make([]byte, 64<<10), 4<<20)
		for scan.Scan() {
			b.Counts.Total++
			var line struct {
				ID   string `json:"custom_id"`
				Body struct {
					Messages []struct{ Role, Content string } `json:"messages"`
				} `json:"body"`
			}
			if json.Unmarshal(scan.Bytes(), &line) != nil || len(line.Body.Messages) == 0 {
				panic("synthetic request")
			}
			if f.missing && b.Counts.Total == 1 {
				b.Counts.Failed++
				continue
			}
			be := &backend{invalid: f.invalid}
			completion := be.Generate(context.Background(), runner.Request{Input: line.Body.Messages[len(line.Body.Messages)-1].Content})
			body := map[string]any{"model": "gpt-6-luna", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(completion.Content)}}}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "prompt_tokens_details": map[string]int{"cached_tokens": 0, "cache_write_tokens": 0}}}
			json.NewEncoder(&out).Encode(map[string]any{"custom_id": line.ID, "response": map[string]any{"status_code": 200, "body": body}})
			b.Counts.Completed++
		}
		f.files[b.OutputFileID] = out.Bytes()
		f.batches = append(f.batches, b)
		if f.loseCreate && f.creates == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		json.NewEncoder(w).Encode(b)
	case r.Method == "GET" && r.URL.Path == "/v1/batches":
		json.NewEncoder(w).Encode(map[string]any{"data": f.batches, "has_more": false})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/batches/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/batches/")
		for _, b := range f.batches {
			if b.ID == id {
				json.NewEncoder(w).Encode(b)
				return
			}
		}
		http.NotFound(w, r)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/files/") && strings.HasSuffix(r.URL.Path, "/content"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/files/"), "/content")
		raw, ok := f.files[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.breakDownload {
			f.breakDownload = false
			w.Header().Set("Content-Length", fmt.Sprint(len(raw)+100))
			w.Write(raw[:len(raw)/2])
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Write(raw)
	default:
		http.NotFound(w, r)
	}
}

const testBatchReserve int64 = 40_000_000
const testBatchCost int64 = 10_000_000

func batchFixture(t *testing.T, f *batchServer, oneWave bool) (*env, batchPlan, string, *openaicompat.BatchClient) {
	t.Helper()
	e := newEnv(t)
	rp := filepath.Join(e.root, "batch-runner.json")
	price := filepath.Join(e.root, "batch-price.json")
	dir := filepath.Join(e.root, "batch")
	write(t, rp, []byte(fmt.Sprintf(`{"provider":"openai-batch","base_url":%q,"model":"gpt-6-luna","model_revision":"synthetic","reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"SYNTHETIC_KEY_UNSET"}`, f.server.URL+"/v1")))
	client, err := batchClient(rp, false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, price, []byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":50000000000,"output":250000000000,"cache_read":5000000000,"cache_write":62500000000},"reserve":{"pico_per_call":40000000,"applies_when":{"max_input_bytes":69632,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(client.Profile()))))
	var job string
	raw, err := os.ReadFile(e.job)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(raw, &job) != nil {
		t.Fatal("job")
	}
	parents := filepath.Join(e.root, "parents.json")
	// Duplicate config provenance must not duplicate installed windows.
	raw, _ = json.Marshal(parentManifest{Jobs: []string{job, job}, Windows: e.p.Windows, Conversations: 1})
	write(t, parents, raw)
	cap := testBatchReserve + int64(len(e.p.Groups))*testBatchCost
	if oneWave {
		cap = int64(len(e.p.Groups)+1) * testBatchReserve
	}
	p, err := prepareBatch(context.Background(), e.data, dir, parents, rp, price, cap)
	if err != nil {
		t.Fatal("prepare Batch", err)
	}
	return e, p, dir, client
}

func TestBatchFullScopeWavesLostCreateAndDownloadReplay(t *testing.T) {
	f := newBatchServer(t)
	f.loseCreate = true
	f.breakDownload = true
	e, p, dir, client := batchFixture(t, f, false)
	ctx := context.Background()
	if p.Windows != e.p.Windows || p.Groups != len(e.p.Groups) || p.Beliefs != e.p.Windows {
		t.Fatalf("scope %+v", p)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "PLAN.json"))
	if err != nil || len(raw) > 8192 || bytes.Contains(raw, []byte("Synthetic unique fact")) {
		t.Fatal("plan retains full inputs", err)
	}
	loaded, err := loadBatchPlan(dir)
	if err != nil || loaded.ID != p.ID {
		t.Fatal("load", err)
	}
	before, err := p.status(dir)
	if err != nil || before.Calls != 0 || before.Money.Total() != 0 {
		t.Fatal("offline reserves", before, err)
	}
	f.mu.Lock()
	offlineRequests := f.creates + f.uploads
	f.mu.Unlock()
	if offlineRequests != 0 {
		t.Fatal("offline prepare sent requests")
	}
	waves := 0
	for before.Unassigned > 0 {
		waves++
		id := fmt.Sprintf("wave%d", waves)
		frozen, err := p.prepareShard(ctx, dir, id)
		if err != nil {
			t.Fatal("shard", err)
		}
		again, err := p.prepareShard(ctx, dir, id)
		if err != nil || again.Binding != frozen.Binding {
			t.Fatal("freeze replay", err)
		}
		s, err := p.submit(ctx, dir, id, client)
		if waves == 1 {
			if err == nil || !s.CreateIntent || s.RemoteID != "" {
				t.Fatal("lost Create not held", s, err)
			}
			s, err = p.submit(ctx, dir, id, client) // reopen DB; Find, never a second Create
		}
		if err != nil || s.RemoteID == "" {
			t.Fatal("submit", err)
		}
		if _, err = p.submit(ctx, dir, id, client); err != nil {
			t.Fatal("submit replay", err)
		}
		if waves == 1 {
			if _, err = p.collect(ctx, dir, id, client); err == nil {
				t.Fatal("partial download accepted")
			}
			r, err := p.status(dir)
			if err != nil || r.Money.OpenReservePico == 0 || r.Money.SettledPico != 0 {
				t.Fatal("download released reserve", r, err)
			}
		}
		if _, err = p.collect(ctx, dir, id, client); err != nil {
			t.Fatal("collect retry", err)
		}
		if _, err = p.collect(ctx, dir, id, client); err != nil {
			t.Fatal("collect replay", err)
		}
		r, err := p.applyBatch(ctx, dir)
		if err != nil {
			t.Fatal("apply", err)
		}
		r2, err := p.applyBatch(ctx, dir)
		if err != nil || r2.Written != r.Written {
			t.Fatal("apply replay", err)
		}
		before, err = p.status(dir)
		if err != nil {
			t.Fatal(err)
		}
	}
	if waves < 2 || before.Accepted != p.Groups || before.Written != p.Groups || before.Calls != p.Groups || before.Money.SettledPico != int64(p.Groups)*testBatchCost || before.Money.OpenReservePico != 0 || before.Money.UnknownReservePico != 0 || notes(t, e) != p.Groups {
		t.Fatalf("final waves=%d %+v", waves, before)
	}
	f.mu.Lock()
	creates, uploads := f.creates, f.uploads
	f.mu.Unlock()
	if creates != waves || uploads != waves {
		t.Fatal("duplicate paid submit", creates, uploads, waves)
	}
	nodes, err := os.ReadFile(filepath.Join(dir, "NODES.jsonl"))
	if err != nil || bytes.Count(nodes, []byte{'\n'}) != p.Groups {
		t.Fatal("node stream", err)
	}
	for _, name := range []string{"PLAN.json", "run.db", "REPORT.json", "NODES.jsonl"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("private artifact mode", name, err)
		}
	}
}

func TestBatchInvalidSupportIsChargedAndMissingResultStaysHeld(t *testing.T) {
	for _, kind := range []string{"invalid", "missing"} {
		t.Run(kind, func(t *testing.T) {
			f := newBatchServer(t)
			f.invalid = kind == "invalid"
			f.missing = kind == "missing"
			e, p, dir, client := batchFixture(t, f, true)
			ctx := context.Background()
			if _, err := p.prepareShard(ctx, dir, "all"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.submit(ctx, dir, "all", client); err != nil {
				t.Fatal(err)
			}
			if _, err := p.collect(ctx, dir, "all", client); err != nil {
				t.Fatal(err)
			}
			r, err := p.applyBatch(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "invalid" {
				if r.States[string(rundb.StateProtocolError)] != p.Groups || r.Money.SettledPico != int64(p.Groups)*testBatchCost || r.Written != 0 || notes(t, e) != 0 {
					t.Fatalf("invalid support %+v", r)
				}
				db, err := rundb.OpenReadOnly(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				g, _, err := loadGroup(db, 1)
				if err != nil {
					t.Fatal(err)
				}
				attempts, err := db.Attempts(g.ID)
				if err != nil || len(attempts) != 1 || attempts[0].OutputJSON == "" {
					t.Fatal("rejected output lost", err)
				}
			} else if r.Money.UnknownReservePico != p.Reserve || r.Money.OpenReservePico != 0 || r.Written != p.Groups-1 {
				t.Fatalf("missing refunded %+v", r)
			}
			if _, err = p.prepareShard(ctx, dir, "retry"); err == nil {
				t.Fatal("automatic retry selected an assigned group")
			}
		})
	}
}

func TestBatchApplyReplaysCrashAfterRemember(t *testing.T) {
	f := newBatchServer(t)
	e, p, dir, client := batchFixture(t, f, true)
	ctx := context.Background()
	if _, err := p.prepareShard(ctx, dir, "all"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.submit(ctx, dir, "all", client); err != nil {
		t.Fatal(err)
	}
	if _, err := p.collect(ctx, dir, "all", client); err != nil {
		t.Fatal(err)
	}
	db, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := loadGroup(db, 1)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.Attempts(g.ID)
	db.Close()
	if err != nil || len(attempts) != 1 {
		t.Fatal("attempts", err)
	}
	w, err := g.write([]byte(attempts[0].OutputJSON))
	if err != nil {
		t.Fatal(err)
	}
	w.RequestID = p.scope() + ":" + g.ID
	svc, err := minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Remember(ctx, auth, w); err != nil {
		t.Fatal(err)
	}
	svc.Close() // process dies before gist_applied row
	r, err := p.applyBatch(ctx, dir)
	if err != nil || r.Written != p.Groups || notes(t, e) != p.Groups {
		t.Fatal("Remember replay", r, err)
	}
}

func TestBatchInstalledInventoryDoesNotShrinkToParentTasks(t *testing.T) {
	f := newBatchServer(t)
	e, p, _, _ := batchFixture(t, f, true)
	meta, err := sql.Open("sqlite", "file:"+filepath.Join(e.data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = meta.Exec(`DELETE FROM extraction_tasks WHERE work_key=(SELECT work_key FROM extraction_tasks LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	meta.Close()
	parents := filepath.Join(e.root, "parents.json")
	copy, err := prepareBatch(context.Background(), e.data, filepath.Join(e.root, "batch2"), parents, p.RunnerFile, p.PriceFile, p.CapPico)
	if err != nil || copy.Windows != p.Windows || copy.Beliefs != p.Beliefs {
		t.Fatal("job filter shrank installed union", copy, err)
	}
	manifest := p.Parents
	manifest.Windows++
	raw, _ := json.Marshal(manifest)
	write(t, parents, raw)
	badDir := filepath.Join(e.root, "bad-count")
	if _, err = prepareBatch(context.Background(), e.data, badDir, parents, p.RunnerFile, p.PriceFile, p.CapPico); err == nil {
		t.Fatal("incomplete scope accepted")
	}
	if _, err = os.Stat(badDir); !os.IsNotExist(err) {
		t.Fatal("count refusal wrote run directory")
	}
}

func TestBatchHelpAndHostedGuardArePreIO(t *testing.T) {
	for _, help := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := execute(context.Background(), []string{"--phase", "batch-submit", "--run-dir", "/unreadable", help}, &out); err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{"batch-prepare", "batch-collect", "batch-apply", "--parent-jobs", "--cap-usd", "24h", "16MiB", "unknown", "run.db"} {
			if !strings.Contains(out.String(), token) {
				t.Fatal("missing help", token)
			}
		}
	}
	var out bytes.Buffer
	if err := execute(context.Background(), []string{"--phase", "batch-submit", "--run-dir", "/unreadable"}, &out); err != model.ErrDenied {
		t.Fatal("hosted guard read plan/credentials", err)
	}
}

func TestBatchUnresolvedCreateDoesNotRepeatPaidRequest(t *testing.T) {
	for _, matches := range []int{0, 2} {
		t.Run(fmt.Sprint(matches), func(t *testing.T) {
			f := newBatchServer(t)
			f.loseCreate = true
			_, p, dir, client := batchFixture(t, f, true)
			ctx := context.Background()
			if _, err := p.prepareShard(ctx, dir, "all"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.submit(ctx, dir, "all", client); err == nil {
				t.Fatal("expected lost reply")
			}
			before, err := p.status(dir)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			if matches == 0 {
				f.batches = nil
			} else {
				duplicate := f.batches[0]
				duplicate.ID = "ambiguous_batch"
				f.batches = append(f.batches, duplicate)
			}
			f.mu.Unlock()
			for range 2 {
				if _, err = p.submit(ctx, dir, "all", client); err == nil {
					t.Fatal("unresolved Create accepted")
				}
			}
			after, err := p.status(dir)
			if err != nil || after.Money != before.Money || after.Calls != before.Calls {
				t.Fatal("unresolved hold changed", after, err)
			}
			f.mu.Lock()
			creates := f.creates
			f.mu.Unlock()
			if creates != 1 {
				t.Fatal("paid Create repeated", creates)
			}
		})
	}
}

func TestBatchDeletedSourceAfterCollectionIsNotRemembered(t *testing.T) {
	f := newBatchServer(t)
	e, p, dir, client := batchFixture(t, f, true)
	ctx := context.Background()
	if _, err := p.prepareShard(ctx, dir, "all"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.submit(ctx, dir, "all", client); err != nil {
		t.Fatal(err)
	}
	if _, err := p.collect(ctx, dir, "all", client); err != nil {
		t.Fatal(err)
	}
	meta, err := sql.Open("sqlite", "file:"+filepath.Join(e.data, "minerva.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	var artifact string
	err = meta.QueryRow(`SELECT artifact_id FROM event_revisions LIMIT 1`).Scan(&artifact)
	meta.Close()
	if err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.DeleteArtifact(ctx, auth, artifact); err != nil {
		t.Fatal(err)
	}
	svc.Close()
	r, err := p.applyBatch(ctx, dir)
	if err == nil || r.ApplyErrors != p.Groups || r.Written != 0 || notes(t, e) != 0 || r.Money.SettledPico != int64(p.Groups)*testBatchCost {
		t.Fatal("stale source wrote/refunded", r, err)
	}
}

func TestBatchConflictingDuplicateDoesNotBookTwice(t *testing.T) {
	f := newBatchServer(t)
	_, p, dir, client := batchFixture(t, f, true)
	ctx := context.Background()
	if _, err := p.prepareShard(ctx, dir, "all"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.submit(ctx, dir, "all", client); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	file := f.batches[0].OutputFileID
	first := bytes.SplitN(f.files[file], []byte{'\n'}, 2)[0]
	var line map[string]any
	json.Unmarshal(first, &line)
	line["response"].(map[string]any)["status_code"] = float64(503)
	conflict, _ := json.Marshal(line)
	f.files[file] = append(append(append(append([]byte{}, first...), '\n'), first...), '\n')
	f.files[file] = append(append(f.files[file], conflict...), '\n')
	f.mu.Unlock()
	if _, err := p.collect(ctx, dir, "all", client); err == nil {
		t.Fatal("conflicting line accepted")
	}
	r, err := p.status(dir)
	if err != nil || r.Accepted != 1 || r.Money.SettledPico != testBatchCost || r.Money.OpenReservePico != int64(p.Groups-1)*p.Reserve {
		t.Fatal("duplicate changed booking", r, err)
	}
}
