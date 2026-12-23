package morpheus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

const (
	reuseEvents = 2_000 // one long linked chain
	reuseSeg    = 12_000
)

// reuseRig is one long conversation (20k chained events, about a hundred windows) and a batch run.
type reuseRig struct {
	e      *env
	b      *BatchRun
	client *openaicompat.BatchClient
	srv    *httptest.Server
	plan   batchPlan
}

func newReuseRig(t *testing.T) *reuseRig {
	t.Helper()
	r := &reuseRig{e: newEnvSized(t, true, reuseEvents, reuseSeg, time.Now().UTC())}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "POST /v1/files":
			io.Copy(io.Discard, req.Body)
			io.WriteString(w, `{"id":"file_in"}`)
		case "POST /v1/batches":
			conn, _, _ := w.(http.Hijacker).Hijack() // lost reply: submit stops after admitting every entry
			conn.Close()
		case "GET /v1/files/file_out/content":
			w.Write(r.output())
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(r.srv.Close)
	var err error
	r.client, err = openaicompat.NewBatch(openaicompat.Config{BaseURL: r.srv.URL + "/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	e := r.e
	e.cfg.RunnerProfile, e.cfg.RunnerProfileID = r.client.Profile(), model.RunnerProfileDigest(r.client.Profile())
	e.job = e.newJob("reuse-ledger", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(1_000_000_000), MaxCallsPerWork: 1})
	x, err := New(pa, e.st, BackendGenerator(r.client), batchTestPrice{}, nil, Config{Owner: "reuse-test", Template: &e.tmpl, Apply: e.st})
	if err != nil {
		t.Fatal(err)
	}
	r.b, err = NewBatchRun(x, e.st, r.client, filepath.Join(e.root, "batch"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(x, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.Plan(e.ctx); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *reuseRig) output() []byte {
	var raw []byte
	for _, v := range r.plan.Entries {
		body := map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(outputFor(v.Request, "good"))}}}, "usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 10}}
		line, _ := json.Marshal(map[string]any{"custom_id": v.Request.AttemptID, "response": map[string]any{"status_code": 200, "body": body}})
		raw = append(append(raw, line...), '\n')
	}
	return raw
}

func (r *reuseRig) prepare(t *testing.T) batchPlan {
	t.Helper()
	sqlite.SourceReads.Store(0)
	recuts.Store(0)
	sum, err := r.b.Prepare(r.e.ctx, r.e.job.ID, BatchLimits{Requests: 1000, FileBytes: 64 << 20, InputTokens: 1 << 40})
	if err != nil || sum.Requests < 50 {
		t.Fatalf("prepare %+v %v", sum, err)
	}
	p, _, err := r.b.load(r.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.plan = p
	return p
}

func (r *reuseRig) wantOneRead(t *testing.T, op string, recut int64) {
	t.Helper()
	if n := sqlite.SourceReads.Load(); n != 1 {
		t.Fatalf("%s read the conversation %d times, want 1", op, n)
	}
	if n := recuts.Load(); n != recut {
		t.Fatalf("%s recut the conversation %d times, want %d", op, n, recut)
	}
}

func TestBatchPrepareReadsConversationOnce(t *testing.T) {
	r := newReuseRig(t)
	r.prepare(t)
	r.wantOneRead(t, "prepare", 1)
}

func TestBatchSubmitReadsConversationOnce(t *testing.T) {
	r := newReuseRig(t)
	p := r.prepare(t)
	sqlite.SourceReads.Store(0)
	if _, err := r.b.Submit(r.e.ctx); err == nil {
		t.Fatal("the lost create reply was accepted")
	}
	if n := r.e.count("SELECT count(*) FROM extraction_attempts"); n != len(p.Entries) {
		t.Fatalf("submit admitted %d of %d entries", n, len(p.Entries))
	}
	r.wantOneRead(t, "submit", 1) // the recut counter was reset by prepare; submit never cuts
}

func TestBatchCollectReadsConversationOnce(t *testing.T) {
	r := newReuseRig(t)
	p := r.prepare(t)
	if _, err := r.b.Submit(r.e.ctx); err == nil {
		t.Fatal("the lost create reply was accepted")
	}
	_, state, err := r.b.load(r.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	state.Remote = &openaicompat.Batch{ID: "batch_1", InputFileID: "file_in", Endpoint: openaicompat.BatchEndpoint, Status: "completed", OutputFileID: "file_out", Metadata: map[string]string{"minerva_plan": p.ID}}
	state.Remote.Counts.Total, state.Remote.Counts.Completed = len(p.Entries), len(p.Entries)
	if err = r.b.save(state); err != nil {
		t.Fatal(err)
	}
	sqlite.SourceReads.Store(0)
	sum, err := r.b.Collect(r.e.ctx)
	if err != nil || sum.Accounted != len(p.Entries) || sum.Applied != len(p.Entries) {
		t.Fatalf("collect %+v %v", sum, err)
	}
	r.wantOneRead(t, "collect", 1)
}

// A change that lands between two windows is seen by the next window's guard, exactly as
// with a fresh read per window: the stored capture is stale and submit stops there.
func TestBatchSubmitRefusesSourceChangedBetweenWindows(t *testing.T) {
	for name, change := range map[string]string{
		"leaf": fmt.Sprintf("UPDATE conversations SET active_leaf_event_id='a/e%d' WHERE id='c1'", reuseEvents-1),
		"revision": `INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) SELECT event_id,2,artifact_id,'changed',body,raw,part_raw FROM event_revisions WHERE event_id='a/e5' AND revision=1;
UPDATE events SET current_revision=2 WHERE id='a/e5'`,
		"deleted": "UPDATE events SET deleted=1 WHERE id='a/e7'",
	} {
		t.Run(name, func(t *testing.T) {
			r := newReuseRig(t)
			p := r.prepare(t)
			n := 0
			r.b.st = &changeAfter{DriverStore: r.b.st, after: 3, do: func() {
				n++
				if _, err := r.e.raw.ExecContext(r.e.ctx, change); err != nil {
					t.Fatal(err)
				}
			}}
			_, err := r.b.Submit(r.e.ctx)
			if n != 1 || model.ReasonOf(err) == "" || model.ReasonOf(err) == model.ReasonLeaseLost {
				t.Fatalf("submit after a source change: changed=%d err=%v", n, err)
			}
			if got := r.e.count("SELECT count(*) FROM extraction_attempts"); got != 3 || got >= len(p.Entries) {
				t.Fatalf("admitted %d attempts, want exactly the 3 before the change", got)
			}
		})
	}
}

// changeAfter runs do once, after the given number of attempts were queued.
type changeAfter struct {
	DriverStore
	after int
	do    func()
}

func (c *changeAfter) QueueAttempt(ctx context.Context, a model.Auth, f model.ProcessingFence, id string, t model.ClaimToken) error {
	err := c.DriverStore.QueueAttempt(ctx, a, f, id, t)
	if c.after--; c.after == 0 {
		c.do()
	}
	return err
}
