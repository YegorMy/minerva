package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/extraction"
	"aluna/minerva/extraction/segment"
	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

type backend struct {
	profile    runner.Profile
	p2         bool
	calls      atomic.Int64
	unknown    bool
	delay      time.Duration
	invalid    bool
	upperQuote bool
	cancel     bool
	entered    chan struct{}
}

func (b *backend) Profile() runner.Profile { return b.profile }
func (b *backend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	n := b.calls.Add(1)
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	if b.cancel {
		b.entered <- struct{}{}
		<-ctx.Done()
	}
	one, in, out, zero := int64(1), int64(100), int64(20), int64(0)
	if b.cancel || (b.unknown && n == 1) {
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{ProviderRequests: &one, Cost: runner.Cost{Source: runner.CostUnknown}}}
	}
	var payload []byte
	if b.p2 {
		var wire model.WireConversation
		if json.Unmarshal([]byte(req.Input), &wire) != nil {
			panic("bad synthetic wire")
		}
		ev := wire.Events[0]
		quote := ev.Text[:min(20, len(ev.Text))]
		payload, _ = json.Marshal(extraction.ExtractionOutput{SchemaVersion: extraction.OutputSchemaVersion, Items: []extraction.ExtractionItem{{LocalID: "i1", Statement: quote, RecordKind: model.RecordFact, Basis: "reported", Actor: "user", Scope: extraction.ItemScope{Kind: "unknown"}, OccurredAt: extraction.ItemTime{Kind: extraction.TimeUnknown}, ValidFrom: extraction.ItemTime{Kind: extraction.TimeUnknown}, Evidence: []extraction.ItemEvidence{{Alias: ev.EventID, Quote: quote}}}}})
	} else {
		var input struct {
			Windows []model.WireConversation `json:"windows"`
			Facts   []fact                   `json:"facts"`
		}
		if json.Unmarshal([]byte(req.Input), &input) != nil {
			panic("bad gist input")
		}
		var ids []string
		for _, f := range input.Facts {
			if len(ids) < 8 {
				ids = append(ids, f.Alias)
			}
		}
		ev := input.Windows[0].Events[0]
		alias := ev.EventID
		if b.invalid {
			alias = "invented"
		}
		quote := ev.Text[:min(20, len(ev.Text))]
		if b.upperQuote {
			quote = strings.ToUpper(quote)
		}
		payload, _ = json.Marshal(map[string]any{"summary": "Synthetic retelling supported by the source and facts.", "fact_ids": ids, "evidence": []any{map[string]string{"alias": alias, "quote": quote}}})
	}
	return runner.Completion{Status: runner.StatusOK, Content: payload, Usage: runner.Usage{ProviderRequests: &one, InputTokens: &in, OutputTokens: &out, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero, Cost: runner.Cost{Source: runner.CostUnknown}}}
}

type env struct {
	root, data, dir, rp, price, ledger, job string
	p                                       plan
	be                                      *backend
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{root: t.TempDir()}
	e.data = filepath.Join(e.root, "store-b")
	e.dir = filepath.Join(e.root, "gists")
	e.rp = filepath.Join(e.root, "runner.json")
	e.price = filepath.Join(e.root, "price.json")
	e.ledger = filepath.Join(e.root, "ledger.jsonl")
	e.job = filepath.Join(e.root, "p2-job.json")
	write(t, e.ledger, nil)
	raw := []byte(`{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"synthetic","reasoning_effort":"high","max_output_tokens":16000,"schema_mode":"native","api_key_env":"SYNTHETIC_KEY_UNSET"}`)
	write(t, e.rp, raw)
	t.Setenv("SYNTHETIC_KEY_UNSET", "")
	settings, err := runnerconfig.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	be, err := runnerconfig.New(settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "fake", true }})
	if err != nil {
		t.Fatal(err)
	}
	e.be = &backend{profile: be.Profile()}
	write(t, e.price, []byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":100000000000,"output":500000000000,"cache_read":10000000000,"cache_write":125000000000},"reserve":{"pico_per_call":16704000000,"applies_when":{"max_input_bytes":69632,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile()))))
	export := filepath.Join(e.root, "export")
	if err = os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	mapping := map[string]any{}
	for i := 1; i <= 4; i++ {
		parent := any(nil)
		if i > 1 {
			parent = fmt.Sprint(i - 1)
		}
		mapping[fmt.Sprint(i)] = map[string]any{"id": fmt.Sprint(i), "parent": parent, "children": []string{}, "message": map[string]any{"id": fmt.Sprint(i), "author": map[string]string{"role": "user"}, "create_time": float64(time.Now().UTC().UnixNano()) / 1e9, "content": map[string]any{"content_type": "text", "parts": []string{fmt.Sprintf("Synthetic unique fact number %d. %s", i, strings.Repeat("padding ", 60))}}}}
	}
	b, _ := json.Marshal([]any{map[string]any{"conversation_id": "synthetic", "current_node": "4", "mapping": mapping}})
	write(t, filepath.Join(export, "conversations.json"), b)
	ctx := context.Background()
	svc, err := minerva.Open(ctx, e.data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ImportPath(ctx, auth, "chatgpt", "chatgpt-web", "owner", export); err != nil {
		t.Fatal(err)
	}
	if err = svc.Close(); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(e.data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, e.data, blobs)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := st.PutTimeBinding(ctx, auth, "owner", model.TimeBinding{Version: model.TimeBindingVersion, Provider: "chatgpt", Origin: "chatgpt-web", ScopeKind: "corpus", ScopeID: "test", Zone: "Europe/Moscow"})
	if err != nil {
		t.Fatal(err)
	}
	probes, _, err := st.ListConversationProbes(ctx, auth, "owner", "", 100)
	if err != nil || len(probes) != 1 {
		t.Fatal("probes")
	}
	cs, err := runner.CompileSchema(extraction.OutputSchema())
	if err != nil {
		t.Fatal(err)
	}
	cfg := model.ExtractionConfig{Version: model.ConfigVersion, PromptSHA256: string(ident.HashBytes([]byte("P2 test"))), SchemaSHA256: string(ident.HashBytes(cs.Canonical())), OutputSchemaVer: extraction.OutputSchemaVersion, RunnerProfile: be.Profile(), RunnerProfileID: model.RunnerProfileDigest(be.Profile()), SegmentationSpec: segment.SpecSHA256(), SegmentBytes: 1300, WireFormat: model.WireFormatVersion, VisibleParts: model.VisiblePartsVersion, MappingVersion: model.MappingVersion, ResolverVersion: model.ResolverVersion, ApplyPolicy: model.ApplyPolicyVersion, TimePolicy: model.TimePolicyVersion, TimeBindingSHA256: binding, SourceNamespace: "synthetic"}
	prices, err := readPrices(e.price)
	if err != nil {
		t.Fatal(err)
	}
	spec := model.JobSpec{SpaceID: "owner", Principal: auth.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: []string{probes[0].ConversationID}, LedgerID: "p2", PriceTableID: prices.PriceTableID(), Budget: model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(1_000_000_000_000), MaxCallsPerWork: 1}}
	p2 := &backend{profile: be.Profile(), p2: true}
	tmpl := morpheus.RequestTemplate{Instructions: "P2 test", Schema: extraction.OutputSchema(), Limits: limits}
	ex, err := morpheus.New(auth, st, morpheus.BackendGenerator(p2), prices, nil, morpheus.Config{Owner: "test", Template: &tmpl, Apply: st})
	if err != nil {
		t.Fatal(err)
	}
	d, err := morpheus.NewDriver(ex, st, morpheus.DriverConfig{Auth: auth, Space: "owner", Spec: &spec})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(sum.JobID)
	write(t, e.job, b)
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	e.p, err = prepare(ctx, e.data, e.dir, e.job, e.rp, e.price, e.ledger)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.p.Groups) < 2 {
		t.Fatalf("fixture did not make adjacent groups: windows=%d groups=%d", e.p.Windows, len(e.p.Groups))
	}
	return e
}
func ledgerLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(strings.TrimSpace(string(b)), "\n") + 1
}
func notes(t *testing.T, e *env) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.data, "minerva.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow(`SELECT count(*) FROM belief_revisions WHERE json_extract(body,'$.record_kind')='note'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func TestGistsRememberPremisesEvidenceAndReplay(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p, err := loadPlan(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := p.run(ctx, e.dir, e.be)
	if err != nil || rep.Written != len(p.Groups) {
		t.Fatalf("run %+v %v", rep, err)
	}
	for _, n := range rep.Nodes {
		if len(n.Premises) == 0 || len(n.Evidence) == 0 || n.Context == "" {
			t.Fatal("missing support")
		}
	}
	count := e.be.calls.Load()
	again, err := p.run(ctx, e.dir, e.be)
	if err != nil || e.be.calls.Load() != count || notes(t, e) != len(p.Groups) || again.Written != rep.Written {
		t.Fatalf("replay %v", err)
	}
	s, err := p.settle(ctx, e.dir)
	if err != nil || s.UnknownReservePico != 0 || s.SettledPico != int64(len(p.Groups))*20_000_000 {
		t.Fatalf("money %+v %v", s, err)
	}
	if _, err = p.settle(ctx, e.dir); err != nil || ledgerLines(t, e.ledger) != 2 {
		t.Fatal("double settlement")
	}
	if _, err = p.run(ctx, e.dir, e.be); err == nil || e.be.calls.Load() != count {
		t.Fatal("closed run dispatched")
	}
}
func TestInvalidOrUnknownGistIsNotRememberedOrRetried(t *testing.T) {
	for _, kind := range []string{"unknown", "bad support"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			if kind == "unknown" {
				e.be.unknown = true
			} else {
				e.be.invalid = true
			}
			rep, err := e.p.run(context.Background(), e.dir, e.be)
			if err == nil {
				t.Fatal("partial run should fail")
			}
			count := e.be.calls.Load()
			if _, err = e.p.run(context.Background(), e.dir, e.be); err == nil || e.be.calls.Load() != count {
				t.Fatal("failed/unknown resent")
			}
			want := 0
			if kind == "unknown" {
				want = len(e.p.Groups) - 1
			}
			if notes(t, e) != want || rep.Written != want {
				t.Fatal("unsupported gist written")
			}
			if kind == "bad support" {
				db, openErr := rundb.Open(e.dir)
				if openErr != nil {
					t.Fatal(openErr)
				}
				attempts, readErr := db.Attempts(e.p.Groups[0].ID)
				db.Close()
				if readErr != nil || len(attempts) != 1 || attempts[0].OutputJSON == "" || attempts[0].OutputSHA == "" || attempts[0].ErrorCode != "gist_unknown_alias" {
					t.Fatalf("rejected payload was not preserved: attempts=%d error=%v", len(attempts), readErr)
				}
				if rep.ErrorCodes["gist_unknown_alias"] != len(e.p.Groups) {
					t.Fatalf("reason counts: %+v", rep.ErrorCodes)
				}
			}
			s, err := e.p.settle(context.Background(), e.dir)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "unknown" && s.UnknownReservePico != e.p.Reserve {
				t.Fatal("unknown reserve released")
			}
		})
	}
}
func TestGistSupportRejectsUnknownRefsAndQuotes(t *testing.T) {
	e := newEnv(t)
	g := e.p.Groups[0]
	var input struct {
		Windows []model.WireConversation `json:"windows"`
	}
	json.Unmarshal([]byte(g.Input), &input)
	ev := input.Windows[0].Events[0]
	for _, v := range []any{map[string]any{"summary": "test", "fact_ids": []string{"invented"}, "evidence": []any{map[string]string{"alias": ev.EventID, "quote": ev.Text[:20]}}}, map[string]any{"summary": "test", "fact_ids": []string{g.Facts[0].Alias}, "evidence": []any{map[string]string{"alias": ev.EventID, "quote": "not in source"}}}} {
		b, _ := json.Marshal(v)
		if _, err := g.write(b); err == nil {
			t.Fatal("unsupported link accepted")
		}
	}
}
func TestHelpAndWrongDestinationDoNotWrite(t *testing.T) {
	for _, h := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := execute(context.Background(), []string{"--phase", "diagnose", h}, &out); err != nil || !strings.Contains(out.String(), "Owner version B only") {
			t.Fatalf("help %v", err)
		}
	}
	if _, err := prepare(context.Background(), filepath.Join(t.TempDir(), "store"), "unused", "x", "x", "x", "x"); err != model.ErrDenied {
		t.Fatal("A destination accepted")
	}
}

func TestFundingCapRefusesBeforeGistCall(t *testing.T) {
	e := newEnv(t)
	a := rundb.Allocation{Scope: "other", Stage: "other", CapPico: 59_000_000_000_000, CallsCap: 1, Funding: rundb.Funding{Source: rundb.FundingLMEOpenAI, LedgerPath: e.ledger, TotalCapPico: 60_000_000_000_000}, Binding: rundb.ExecBinding{CanonicalRoot: e.root, RunDBID: "other.db", InstanceID: "other", ParentPlanID: ident.HashBytes([]byte("other"))}}
	if _, err := rundb.SealAllocation(a, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.run(context.Background(), e.dir, e.be); err == nil || e.be.calls.Load() != 0 {
		t.Fatal("cap allowed call")
	}
}

func TestGistCancelJoinsAndNeverResends(t *testing.T) {
	e := newEnv(t)
	e.be.cancel = true
	e.be.entered = make(chan struct{}, len(e.p.Groups))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.p.run(ctx, e.dir, e.be); done <- err }()
	for range e.p.Groups {
		select {
		case <-e.be.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("call not entered")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("calls not joined")
	}
	e.be.cancel = false
	count := e.be.calls.Load()
	if _, err := e.p.run(context.Background(), e.dir, e.be); err == nil || e.be.calls.Load() != count {
		t.Fatal("unknown resent after cancel")
	}
	s, err := e.p.settle(context.Background(), e.dir)
	if err != nil || s.UnknownReservePico != int64(len(e.p.Groups))*e.p.Reserve {
		t.Fatalf("reserve %+v %v", s, err)
	}
}

func TestMixedIndexIncludesNotesUsingLoopback(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.p.run(ctx, e.dir, e.be); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		json.Unmarshal(raw, &req)
		var data []map[string]any
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []int{1, 2, 3, 4}})
		}
		json.NewEncoder(w).Encode(map[string]any{"model": "m", "data": data, "usage": map[string]int{"prompt_tokens": len(req.Input), "total_tokens": len(req.Input)}})
	}))
	defer server.Close()
	cfg := filepath.Join(e.root, "embedding.json")
	write(t, cfg, []byte(fmt.Sprintf(`{"provider":"openai-compatible","base_url":%q,"model":"m","model_revision":"test","dimensions":4,"normalized":false,"tokenizer":"test","max_tokens":8192,"max_input_runes":4000}`, server.URL+"/v1")))
	result, err := e.p.index(ctx, cfg)
	if err != nil || calls.Load() == 0 {
		t.Fatalf("index %v", err)
	}
	b, _ := json.Marshal(result)
	var g struct {
		Documents int `json:"documents"`
		Vectors   int `json:"vectors"`
	}
	json.Unmarshal(b, &g)
	if g.Documents != e.p.Windows+len(e.p.Groups) || g.Vectors != g.Documents {
		t.Fatalf("notes missing from mixed index %s", b)
	}
}

func TestTemporaryReservePressureDoesNotLeaveGistHole(t *testing.T) {
	e := newEnv(t)
	e.p.Reserve = e.p.cap() * 3 / 4
	e.be.delay = 50 * time.Millisecond
	rep, err := e.p.run(context.Background(), e.dir, e.be)
	if err != nil || rep.Written != len(e.p.Groups) || e.be.calls.Load() != int64(len(e.p.Groups)) {
		t.Fatalf("temporary pressure %+v %v", rep, err)
	}
}

func TestMissingFundingLedgerDoesNotCreateNewBudget(t *testing.T) {
	e := newEnv(t)
	if err := os.Remove(e.ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.run(context.Background(), e.dir, e.be); err == nil || e.be.calls.Load() != 0 {
		t.Fatal("new funding budget created")
	}
	if _, err := os.Stat(e.ledger); !os.IsNotExist(err) {
		t.Fatal("missing ledger recreated")
	}
}
