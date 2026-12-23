package extract

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/internal/worktest"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

type fakeBackend struct {
	model string
	mu    sync.Mutex
	calls int
	kind  string
	fn    func(n int, input string) runner.Completion
}

func (f *fakeBackend) Profile() runner.Profile {
	k := f.kind
	if k == "" {
		k = "openai-compatible"
	}
	return runner.Profile{Kind: k, BaseURL: "http://127.0.0.1:9", Model: f.modelName(), ModelRevision: "r", JSONSchemaMode: runner.SchemaModeNone,
		MaxOutputTokens: 1000, AdapterVersion: "fake"}
}

func (f *fakeBackend) Generate(_ context.Context, req runner.Request) runner.Completion {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	return f.fn(n, req.Input)
}

func (f *fakeBackend) modelName() string {
	if f.model != "" {
		return f.model
	}
	return "gpt-6-luna"
}

func (f *fakeBackend) Calls() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func i64p(v int64) *int64 { return &v }

type src struct {
	EventID string `json:"event_id"`
	Quote   string `json:"quote"`
}

type rec struct {
	Text        string  `json:"text"`
	Basis       string  `json:"basis"`
	RecordKind  string  `json:"record_kind"`
	Subject     string  `json:"subject"`
	Attribution string  `json:"attribution"`
	Scope       string  `json:"scope"`
	ValidFrom   *string `json:"valid_from"`
	ValidTo     *string `json:"valid_to"`
	Sources     []src   `json:"sources"`
}

func mk(basis string, from *string, ss ...src) rec {
	return rec{Text: "t", Basis: basis, RecordKind: "fact", Subject: "s", Attribution: "user", Sources: ss, ValidFrom: from}
}

func okUsage() runner.Usage {
	return runner.Usage{ProviderRequests: i64p(1), InputTokens: i64p(1000), OutputTokens: i64p(200), CacheReadTokens: i64p(0), CacheWriteTokens: i64p(0), ReasoningTokens: i64p(0)}
}

func respond(recs ...rec) runner.Completion {
	b, _ := json.Marshal(map[string]any{"records": recs})
	return runner.Completion{Status: runner.StatusOK, Content: b, Usage: okUsage(), ActualModel: "gpt-6-luna-x"}
}

// smart answers both test conversations deterministically.
func smart(_ int, input string) runner.Completion {
	if strings.Contains(input, `"conv-11"`) {
		return respond(mk("reported", nil, src{"e01#1/0", "orchard-core"}))
	}
	bad := "2026-02-30"
	return respond(
		mk("reported", nil, src{"e05#1/0", "I use pnpm everywhere"}),
		mk("inferred", nil, src{"e05#1/0", "No Yarn"}, src{"e05#1/0", "firm rule"}),
		mk("inferred", nil, src{"e05#1/0", "No Yarn"}, src{"e03#1/0", "Bundle size isn't a concern"}),
		mk("reported", nil, src{"e05#1/0", "text that is not there"}),
		mk("reported", &bad, src{"e05#1/0", "No Yarn"}),
		mk("reported", nil, src{"e05#1/0", "pnpm"}, src{"e05#1/0", "pnpm"}),
	)
}

type env struct {
	dir, exportDir, runDir, freezePath string
	fz                                 Freeze
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func fileRef(t *testing.T, dir, rel string) FileRef {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return FileRef{Path: rel, SHA256: artifact.SHA256Hex(b)}
}

const settingsJSON = `{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"r","temperature":null,"max_output_tokens":1000,"schema_mode":"none","token_limit_param":"","reasoning_effort":"","api_key_env":""}`

func setup(t *testing.T, mut func(*Freeze)) *env {
	t.Helper()
	d := t.TempDir()
	e := &env{dir: d, exportDir: filepath.Join(d, "export"), runDir: filepath.Join(d, "run")}
	for _, f := range []string{"common.txt", "prompt-A.txt", "prompt-B.txt", "schema.json", "input-format.md"} {
		copyFile(t, filepath.Join("testdata", "frozen", f), filepath.Join(d, "frozen", f))
	}
	copyFile(t, "testdata/price-table.json", filepath.Join(d, "price-table.json"))
	if err := os.WriteFile(filepath.Join(d, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// export from both test conversations as one list
	var list []json.RawMessage
	for _, n := range []string{"conv-02", "conv-11"} {
		b, _ := os.ReadFile("testdata/" + n + ".json")
		if n == "conv-11" { // both synthetic sets use e01..: give the second distinct source events
			var c map[string]any
			json.Unmarshal(b, &c)
			for _, ev := range c["events"].([]any) {
				m := ev.(map[string]any)
				m["event"] = "k" + m["event"].(string)
			}
			b, _ = json.Marshal(c)
		}
		list = append(list, b)
	}
	lb, _ := json.Marshal(list)
	in := filepath.Join(d, "convs.json")
	os.WriteFile(in, lb, 0o644)
	if _, err := ExportJSON(ExportJSONOptions{InPath: in, OutDir: e.exportDir, SnapshotID: "snap1"}); err != nil {
		t.Fatal(err)
	}
	e.fz = Freeze{FinancialProtocol: artifact.FinancialProtocol, Schema: FreezeSchema, Stage: "w2", PriceKey: "openai/gpt-6-luna", BackendProfileID: "luna-1",
		RunnerSettings: fileRef(t, d, "settings.json"),
		Prompts:        Prompts{Common: fileRef(t, d, "frozen/common.txt"), ArmA: fileRef(t, d, "frozen/prompt-A.txt"), ArmB: fileRef(t, d, "frozen/prompt-B.txt")},
		ResponseSchema: fileRef(t, d, "frozen/schema.json"), InputFormat: fileRef(t, d, "frozen/input-format.md"),
		AttemptPolicy: AttemptPolicy{MaxAttemptsPerTask: 2}, Limits: CallLimits{TimeoutMS: 5000, MaxOutputTokens: 1000},
		Replication: []Replication{}, PriceTable: fileRef(t, d, "price-table.json"),
		Budget: Budget{CeilingUSD: "1"}}
	if mut != nil {
		mut(&e.fz)
	}
	e.writeFreeze(t)
	return e
}

func (e *env) writeFreeze(t *testing.T) {
	t.Helper()
	b, err := artifact.Marshal(e.fz)
	if err != nil {
		t.Fatal(err)
	}
	e.freezePath = filepath.Join(e.dir, "freeze.json")
	if err := os.WriteFile(e.freezePath, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) opts(be runner.Backend) Options {
	return Options{ExportDir: e.exportDir, RunDir: e.runDir, FreezePath: e.freezePath, Arm: "A", Backend: be, Concurrency: 2,
		Backoff: []time.Duration{time.Millisecond, 2 * time.Millisecond}}
}

func TestExportJSONWireMatchesFrozenInput(t *testing.T) {
	for _, n := range []string{"conv-02", "conv-11"} {
		out := filepath.Join(t.TempDir(), "ex")
		if _, err := ExportJSON(ExportJSONOptions{InPath: "testdata/" + n + ".json", OutDir: out, SnapshotID: "s"}); err != nil {
			t.Fatal(err)
		}
		ex, err := artifact.ReadExport(out)
		if err != nil {
			t.Fatal(err)
		}
		seg := ex.Manifest.Contexts[0].Segments[0]
		got, _ := ex.WireInput(seg)
		want, _ := os.ReadFile("testdata/" + n + ".input.txt")
		if string(got) != string(want) {
			t.Fatalf("%s: wire bytes differ", n)
		}
		als, _ := ex.Aliases(seg)
		if als[0].EventID != "e01" || als[0].Revision != 1 || als[0].Alias != "e01#1/0" {
			t.Fatalf("%+v", als[0])
		}
	}
	if _, err := ExportJSON(ExportJSONOptions{InPath: "testdata/conv-02.json", OutDir: t.TempDir() + "/x", SnapshotID: ""}); err == nil {
		t.Fatal("empty snapshot id accepted")
	}
}

func TestHappyPath(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: smart}
	rep, err := Run(context.Background(), e.opts(be))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tasks != 2 || rep.OK != 2 || be.Calls() != 2 {
		t.Fatalf("%+v", rep)
	}
	s, err := Summarize(e.runDir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Admitted != 5 || s.RejectedByReason["citation_unresolved"] != 1 || s.RejectedByReason["invalid_date"] != 1 || s.Flagged != 1 ||
		s.AcceptedTasks != 2 || s.BundleErrors != 0 || s.ByStatus["ok"] != 2 {
		t.Fatalf("%+v", s)
	}
	if s.InputTokens.Known != 2000 || s.Providers["openai"].UnknownCost != 0 || s.TotalKnownUSD == "0" {
		t.Fatalf("%+v", s)
	}
	sb, _ := json.Marshal(s)
	if strings.Contains(string(sb), "pnpm") || strings.Contains(string(sb), "orchard") {
		t.Fatal("summary leaks record text")
	}
	// ledger: settled, nothing open
	tot, _ := e.totals()
	if tot.OpenCount != 0 || tot.SettledCount != 2 || tot.Settled == 0 {
		t.Fatalf("%+v", tot)
	}
	// records: offsets resolve to the quote, flags and indices as designed
	ex, _ := artifact.ReadExport(e.exportDir)
	st, _ := artifact.ReadJournal(e.runDir)
	var found bool
	for _, id := range st.Order {
		ts := st.Tasks[id]
		b, err := st.LoadAccepted(e.runDir, id)
		if err != nil {
			t.Fatal(err)
		}
		if ts.Started[0].SegmentID != "conv-02" {
			continue
		}
		found = true
		var idx []int
		for _, r := range b.Records {
			idx = append(idx, r.RecordIndex)
		}
		if len(idx) != 4 || idx[0] != 0 || idx[1] != 1 || idx[2] != 2 || idx[3] != 5 {
			t.Fatalf("record indices %v", idx)
		}
		r0 := b.Records[0]
		c := r0.Citations[0]
		_, seg, _ := ex.Segment("conv-02")
		als, _ := ex.Aliases(seg)
		var canon []byte
		for _, a := range als {
			if a.EventID == c.EventID {
				canon, _ = ex.Canonical(a.CanonicalTextSHA256)
			}
		}
		if string(canon[c.Start:c.End]) != "I use pnpm everywhere" || c.Revision != 1 || c.PartIndex != 0 {
			t.Fatalf("%+v", c)
		}
		if len(b.Records[1].Flags) != 1 || b.Records[1].Flags[0] != artifact.FlagInferenceSourceCount || len(b.Records[2].Flags) != 0 {
			t.Fatalf("flags %+v %+v", b.Records[1].Flags, b.Records[2].Flags)
		}
		last := b.Records[3]
		if len(last.Citations) != 1 {
			t.Fatalf("duplicate citations not collapsed: %+v", last.Citations)
		}
		var pv artifact.Provenance
		for _, p := range b.Provenance {
			if p.UnitID == last.UnitID {
				pv = p
			}
		}
		if pv.DuplicateCount != 1 || len(pv.OriginalSourceIndices) != 2 || pv.ExtraMatchCount < 1 {
			t.Fatalf("%+v", pv)
		}
	}
	if !found {
		t.Fatal("conv-02 task missing")
	}
	// second invocation does nothing
	be2 := &fakeBackend{fn: smart}
	rep, err = Run(context.Background(), e.opts(be2))
	if err != nil || be2.Calls() != 0 || rep.AlreadyAccepted != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestReplicateIsNotResume(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: smart}
	if _, err := Run(context.Background(), e.opts(be)); err != nil {
		t.Fatal(err)
	}
	// a different replication schedule is a different run descriptor: refused on this directory
	e.fz.Replication = []Replication{{SegmentID: "conv-11", ReplicateIDs: []string{"r0", "r1"}}}
	e.writeFreeze(t)
	if _, err := Run(context.Background(), e.opts(be)); err == nil {
		t.Fatal("changed freeze accepted on an existing run")
	}
	// in a fresh run directory the schedule creates a separate task per replicate
	e2 := setup(t, func(f *Freeze) {
		f.Replication = []Replication{{SegmentID: "conv-11", ReplicateIDs: []string{"r0", "r1"}}}
	})
	be2 := &fakeBackend{fn: smart}
	rep, err := Run(context.Background(), e2.opts(be2))
	if err != nil || rep.Tasks != 3 || be2.Calls() != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	if rep, err = Run(context.Background(), e2.opts(be2)); err != nil || be2.Calls() != 3 || rep.AlreadyAccepted != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
}

// crashAfterFailure leaves a journal with a failed attempt and a dangling started row.
func crashAfterFailure(t *testing.T, e *env) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := &fakeBackend{fn: func(n int, _ string) runner.Completion {
		cancel() // stop the run after the first call, as a crash would
		return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeTransport, Usage: runner.Usage{ProviderRequests: i64p(1)}}
	}}
	o := e.opts(be)
	o.Concurrency = 1
	Run(ctx, o)
	st, err := artifact.ReadJournal(e.runDir)
	if err != nil {
		t.Fatal(err)
	}
	first := st.Tasks[st.Order[0]].Started[0]
	aid, _ := artifact.HashArray("e1-attempt/1", first.TaskID, 1)
	second := first
	second.AttemptID = aid
	j := worktest.Open(t, e.runDir)
	if err := j.Start(second.TaskID, second.AttemptID, artifact.MustMoney("0.001"), second); err != nil {
		t.Fatal(err)
	}
	j.Close()
}

func TestResumeDanglingBecomesUnknownAndConsumesAttempt(t *testing.T) {
	// 3 attempts allowed: failed, dangling->unknown, then a fresh ok.
	e := setup(t, func(f *Freeze) { f.AttemptPolicy.MaxAttemptsPerTask = 3 })
	crashAfterFailure(t, e)
	be := &fakeBackend{fn: smart}
	rep, err := Run(context.Background(), e.opts(be))
	if err != nil || rep.ResolvedDangling != 1 || rep.OK != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	st, _ := artifact.ReadJournal(e.runDir)
	var statuses []string
	var task *artifact.TaskState
	for _, id := range st.Order {
		if len(st.Tasks[id].Started) == 3 {
			task = st.Tasks[id]
		}
	}
	if task == nil {
		t.Fatal("no task with 3 attempts")
	}
	for _, a := range task.Started {
		f := task.Finished[a.AttemptID]
		statuses = append(statuses, string(f.Status)+"/"+f.Detail)
	}
	if strings.Join(statuses, ",") != "cancelled/,unknown/unresolved_after_restart,ok/" {
		t.Fatalf("%v", statuses)
	}
	if f := task.Finished[task.Started[1].AttemptID]; f.ErrorCode != "unknown_outcome" || f.Cost.UnknownReason == nil {
		t.Fatalf("%+v", f)
	}
	if st.Torn != nil || len(st.Dangling()) != 0 {
		t.Fatal("journal not clean")
	}
}

func TestResumeUnknownExhaustsAttemptBudget(t *testing.T) {
	e := setup(t, nil) // 2 attempts: failed + unknown use both
	crashAfterFailure(t, e)
	be := &fakeBackend{fn: smart}
	o := e.opts(be)
	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Exhausted != 1 || rep.ResolvedDangling != 1 {
		t.Fatalf("%+v", rep)
	}
	s, _ := Summarize(e.runDir)
	if s.AcceptedTasks != 1 { // only the other segment
		t.Fatalf("%+v", s)
	}
}

func TestLedgerCeilingBlocksDispatch(t *testing.T) {
	e := setup(t, func(f *Freeze) { f.Budget.CeilingUSD = "0.0001" })
	be := &fakeBackend{fn: smart}
	rep, err := Run(context.Background(), e.opts(be))
	if !errors.Is(err, artifact.ErrCeiling) || be.Calls() != 0 || !rep.BudgetBlocked {
		t.Fatalf("%+v %v calls=%d", rep, err, be.Calls())
	}
	st, _ := artifact.ReadJournal(e.runDir)
	if len(st.Order) != 0 {
		t.Fatal("attempt_started written without a reservation")
	}
}

func TestLegacyJournalRefusedWithoutRepair(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: smart}
	if _, err := Run(context.Background(), e.opts(be)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(e.runDir, artifact.JournalName)
	raw := []byte(`{"type":"attempt_st`)
	if err := os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.runDir, artifact.WorkDBName))
	be = &fakeBackend{fn: smart}
	if _, err := Run(context.Background(), e.opts(be)); !errors.Is(err, artifact.ErrFinancialProtocol) || be.Calls() != 0 {
		t.Fatalf("%v calls=%d", err, be.Calls())
	}
	after, _ := os.ReadFile(filepath.Join(e.runDir, artifact.WorkDBName))
	tail, _ := os.ReadFile(p)
	if string(before) != string(after) || string(tail) != string(raw) {
		t.Fatal("refused archive changed")
	}
}

func TestRunMismatchRefused(t *testing.T) {
	e := setup(t, nil)
	if _, err := Run(context.Background(), e.opts(&fakeBackend{fn: smart})); err != nil {
		t.Fatal(err)
	}
	e.fz.AttemptPolicy.MaxAttemptsPerTask = 5
	e.writeFreeze(t)
	be := &fakeBackend{fn: smart}
	if _, err := Run(context.Background(), e.opts(be)); err == nil || be.Calls() != 0 {
		t.Fatalf("freeze change accepted: %v", err)
	}
	// arm switch on the same directory is refused too
	e2 := setup(t, nil)
	Run(context.Background(), e2.opts(&fakeBackend{fn: smart}))
	o := e2.opts(&fakeBackend{fn: smart})
	o.Arm = "B"
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("arm change accepted")
	}
}

func TestFreezeRejectsUnfrozenInputsAndHosted(t *testing.T) {
	e := setup(t, nil)
	p := filepath.Join(e.dir, "frozen", "prompt-A.txt")
	os.WriteFile(p, []byte("changed"), 0o644)
	if _, err := LoadFreeze(e.freezePath); err == nil {
		t.Fatal("changed prompt accepted")
	}
	e = setup(t, nil)
	hosted := strings.Replace(settingsJSON, "https://api.openai.com/v1", "https://api.example.com/v1", 1)
	os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte(hosted), 0o644)
	e.fz.RunnerSettings = fileRef(t, e.dir, "settings.json")
	e.writeFreeze(t)
	o := e.opts(nil)
	if _, err := Run(context.Background(), o); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("hosted guard: %v", err)
	}
	// a freeze that pins a different hash than the frozen one is refused even if self-consistent
	e = setup(t, nil)
	os.WriteFile(filepath.Join(e.dir, "frozen", "common.txt"), []byte("x"), 0o644)
	e.fz.Prompts.Common = fileRef(t, e.dir, "frozen/common.txt")
	e.writeFreeze(t)
	if _, err := LoadFreeze(e.freezePath); err == nil {
		t.Fatal("non-frozen common prompt accepted")
	}
}

func TestSubscriptionBackend(t *testing.T) {
	e := setup(t, func(f *Freeze) { f.PriceKey = "anthropic/claude-haiku-5-5"; f.Budget.SubscriptionMaxCallsPerStage = 1 })
	os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte(`{"provider":"claude-cli","model":"claude-haiku-5-5","model_revision":"r","schema_mode":"native"}`), 0o600)
	e.fz.RunnerSettings = fileRef(t, e.dir, "settings.json")
	e.writeFreeze(t)
	be := &fakeBackend{kind: "claude-cli", model: "claude-haiku-5-5", fn: func(n int, in string) runner.Completion {
		c := smart(n, in)
		c.Diagnostics.Detail = "cli_reported_usd_equivalent=0.0123"
		return c
	}}
	o := e.opts(be)
	o.Concurrency = 1
	rep, err := Run(context.Background(), o)
	if !errors.Is(err, artifact.ErrCallCap) || !rep.BudgetBlocked {
		t.Fatalf("%+v %v", rep, err)
	}
	tot, _ := e.totals()
	if tot.Subscription.Calls != 1 || tot.Settled != 0 || tot.OpenCount != 0 || tot.Subscription.InputTokens != 1000 || tot.Subscription.CLIEquivalentKnown.String() != "0.0123" {
		t.Fatalf("%+v", tot)
	}
	st, _ := artifact.ReadJournal(e.runDir)
	for _, id := range st.Order {
		for _, f := range st.Tasks[id].Finished {
			if f.Cost.UnknownReason == nil || *f.Cost.UnknownReason != "subscription_billing" || f.Cost.DerivedUSD != nil {
				t.Fatalf("%+v", f.Cost)
			}
		}
	}
	s, _ := Summarize(e.runDir)
	if s.Providers["anthropic"].SubscriptionCalls != 1 || s.TotalUnknownCostAtt != 0 {
		t.Fatalf("%+v", s.Providers)
	}
}

func TestFailuresAndUnknownKeepReservation(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: func(n int, _ string) runner.Completion {
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome} // usage unknown
	}}
	rep, err := Run(context.Background(), e.opts(be))
	if err != nil || rep.Unknown != 4 || rep.Exhausted != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	tot, _ := e.totals()
	if tot.OpenCount != 4 || tot.Settled != 0 {
		t.Fatalf("unknown outcomes must keep their reservation: %+v", tot)
	}
	s, _ := Summarize(e.runDir)
	if s.TotalUnknownCostAtt != 4 || s.ByErrorCode["unknown_outcome"] != 4 {
		t.Fatalf("%+v", s)
	}
}

func TestSchemaViolationIsAWholeAttemptFailure(t *testing.T) {
	e := setup(t, func(f *Freeze) { f.AttemptPolicy.MaxAttemptsPerTask = 1 })
	be := &fakeBackend{fn: func(int, string) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"records":[{"text":"x"}]}`), Usage: okUsage()}
	}}
	rep, err := Run(context.Background(), e.opts(be))
	if err != nil || rep.Failed != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	s, _ := Summarize(e.runDir)
	if s.Admitted != 0 || s.ByErrorCode["schema_violation"] != 2 {
		t.Fatalf("%+v", s)
	}
	// cost still derived and settled: the call was made
	tot, _ := e.totals()
	if tot.SettledCount != 2 || tot.OpenCount != 0 {
		t.Fatalf("%+v", tot)
	}
}

func TestAdmitEdgeCases(t *testing.T) {
	text := []byte("xx aaaa é yy")
	h := artifact.SHA256Hex(text)
	aliases := map[string]artifact.Alias{
		"w1": {Alias: "w1", EventID: "e1", Revision: 3, PartIndex: 2, SliceStart: 3, SliceEnd: len(text) - 3, CanonicalTextSHA256: h},
		"w2": {Alias: "w2", EventID: "e2", Revision: 1, PartIndex: 0, SliceStart: 0, SliceEnd: 2, CanonicalTextSHA256: h},
	}
	canon := func(string) ([]byte, error) { return text, nil }
	meta := TaskMeta{TaskID: strings.Repeat("a", 64), AttemptID: "a1", Arm: "A", ReplicateID: "r0", SnapshotID: "s", ContextID: "c", SegmentID: "g"}
	pay := func(rs ...rec) []byte { b, _ := json.Marshal(map[string]any{"records": rs}); return b }

	// overlapping matches: first is used, the rest counted
	adm, err := Admit(pay(mk("reported", nil, src{"w1", "aa"})), meta, aliases, canon)
	if err != nil || len(adm.Records) != 1 {
		t.Fatal(err)
	}
	c := adm.Records[0].Citations[0]
	if c != (model.SpanRef{EventID: "e1", Revision: 3, PartIndex: 2, Start: 3, End: 5}) || adm.Provenance[0].ExtraMatchCount != 2 {
		t.Fatalf("%+v %+v", c, adm.Provenance[0])
	}
	// multibyte quote: offsets are bytes
	adm, _ = Admit(pay(mk("reported", nil, src{"w1", "é"})), meta, aliases, canon)
	if c := adm.Records[0].Citations[0]; string(text[c.Start:c.End]) != "é" || c.End-c.Start != 2 {
		t.Fatalf("%+v", c)
	}
	// a quote outside the alias slice does not resolve (w2 slice is "xx")
	adm, _ = Admit(pay(mk("reported", nil, src{"w2", "aaaa"}), mk("reported", nil, src{"nope", "xx"}), mk("reported", nil, src{"w2", "xx"}, src{"w1", "zzz"})), meta, aliases, canon)
	if len(adm.Records) != 0 || len(adm.Rejected) != 3 || adm.Rejected[2].Index != 2 || adm.Rejected[0].ReasonCode != artifact.ReasonCitationUnresolved {
		t.Fatalf("%+v", adm)
	}
	// inferred: two distinct events are fine, same event twice (even different revisions of nothing) flags
	adm, _ = Admit(pay(mk("inferred", nil, src{"w1", "aa"}, src{"w2", "xx"}), mk("inferred", nil, src{"w1", "aa"}, src{"w1", "é"})), meta, aliases, canon)
	if len(adm.Records) != 2 || len(adm.Records[0].Flags) != 0 || len(adm.Records[1].Flags) != 1 || adm.Flagged != 1 {
		t.Fatalf("%+v", adm)
	}
	// dates
	for from, ok := range map[string]bool{"2026-03-02": true, "2026-03-02T10:00:00Z": true, "2026-02-29": false, "tomorrow": false} {
		f := from
		adm, _ = Admit(pay(mk("reported", &f, src{"w1", "aa"})), meta, aliases, canon)
		if (len(adm.Records) == 1) != ok {
			t.Errorf("%s: admitted=%d", from, len(adm.Records))
		}
		if !ok && adm.Rejected[0].ReasonCode != artifact.ReasonInvalidDate {
			t.Errorf("%s: %+v", from, adm.Rejected)
		}
	}
}

func httpFail(status int, detail string) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus, Usage: runner.Usage{ProviderRequests: i64p(1)},
		Diagnostics: runner.Diagnostics{HTTPStatus: status, Detail: detail}}
}

func TestRateLimitBacksOffRetriesAndPersistsDiagnostics(t *testing.T) {
	e := setup(t, func(f *Freeze) { f.AttemptPolicy.MaxAttemptsPerTask = 3 })
	be := &fakeBackend{fn: func(n int, in string) runner.Completion {
		if n <= 2 {
			return httpFail(429, "rate limited")
		}
		return smart(n, in)
	}}
	o := e.opts(be)
	o.Concurrency = 1
	rep, err := Run(context.Background(), o)
	if err != nil || rep.OK != 2 || rep.Failed != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	st, _ := artifact.ReadJournal(e.runDir)
	seen := 0
	for _, id := range st.Order {
		for _, f := range st.Tasks[id].Finished {
			if f.ErrorCode == "http_status" {
				seen++
				if f.HTTPStatus == nil || *f.HTTPStatus != 429 || f.DiagnosticDetail != "rate limited" {
					t.Fatalf("%+v", f)
				}
			}
			if f.Status == runner.StatusOK && f.HTTPStatus != nil {
				t.Fatalf("ok row carries a status: %+v", f)
			}
		}
	}
	if seen != 2 {
		t.Fatal(seen)
	}
	diag, _ := os.ReadFile(filepath.Join(e.runDir, artifact.DiagName))
	if strings.Count(string(diag), "retry_backoff") != 2 || !strings.Contains(string(diag), `"wait_ms":1`) || !strings.Contains(string(diag), `"wait_ms":2`) {
		t.Fatalf("%s", diag)
	}
	s, _ := Summarize(e.runDir)
	if s.ByErrorHTTPStatus["http_status/429"] != 2 {
		t.Fatalf("%+v", s.ByErrorHTTPStatus)
	}
}

func TestClientErrorsAreNotRetriedButRetryableOnesAre(t *testing.T) {
	for status, wantCalls := range map[int]int{400: 2, 401: 2, 404: 2, 408: 4, 409: 4, 500: 4, 503: 4} {
		e := setup(t, nil)
		be := &fakeBackend{fn: func(int, string) runner.Completion { return httpFail(status, "") }}
		if _, err := Run(context.Background(), e.opts(be)); err != nil {
			t.Fatal(err)
		}
		if be.Calls() != wantCalls {
			t.Errorf("http %d: %d calls, want %d", status, be.Calls(), wantCalls)
		}
	}
}

func TestBackoffIsInterruptible(t *testing.T) {
	e := setup(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	be := &fakeBackend{fn: func(int, string) runner.Completion {
		go func() { time.Sleep(50 * time.Millisecond); cancel() }()
		return httpFail(429, "")
	}}
	o := e.opts(be)
	o.Concurrency = 1
	o.Backoff = []time.Duration{time.Hour}
	start := time.Now()
	Run(ctx, o)
	if time.Since(start) > 10*time.Second {
		t.Fatal("backoff ignored cancellation")
	}
	if be.Calls() != 1 {
		t.Fatalf("calls %d", be.Calls())
	}
}

func okHTTP(model string, calls *int) *http.Client {
	return &http.Client{Transport: solRoundTrip(func(r *http.Request) (*http.Response, error) {
		*calls++
		body := `{"model":"` + model + `","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"records\":[]}"}}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}}`
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func TestPriceKeyBindingRealPath(t *testing.T) {
	// matching configuration works through the production config/New path (hosted allowed)
	e := setup(t, nil)
	calls := 0
	o := e.opts(nil)
	o.AllowHosted = true
	o.RunnerOptions.HTTPClient = okHTTP("gpt-6-luna", &calls)
	o.RunnerOptions.LookupEnv = func(string) (string, bool) { return "", false }
	if rep, err := Run(context.Background(), o); err != nil || rep.OK != 2 || calls != 2 {
		t.Fatalf("%+v %v calls=%d", rep, err, calls)
	}
	// stale price key: refused before any dispatch even when hosted is allowed
	e = setup(t, nil)
	raw := strings.Replace(settingsJSON, `"model":"gpt-6-luna"`, `"model":"gpt-6.1-sol"`, 1)
	os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte(raw), 0o600)
	e.fz.RunnerSettings = fileRef(t, e.dir, "settings.json")
	e.writeFreeze(t)
	calls = 0
	o = e.opts(nil)
	o.AllowHosted = true
	o.RunnerOptions.HTTPClient = okHTTP("gpt-6.1-sol", &calls)
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "price_key") || calls != 0 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	// injected backend must also be the pinned model
	e = setup(t, nil)
	if _, err := Run(context.Background(), e.opts(&fakeBackend{model: "other", fn: smart})); err == nil {
		t.Fatal("backend/settings model mismatch accepted")
	}
}

func TestBindPriceKeyRoutes(t *testing.T) {
	cs := func(p, url, m string) runnerconfig.Settings {
		return runnerconfig.Settings{Provider: p, BaseURL: url, Model: m}
	}
	for _, c := range []struct {
		key string
		s   runnerconfig.Settings
		ok  bool
	}{
		{"openai/m", cs("openai-compatible", "https://api.openai.com/v1", "m"), true},
		{"openai/m", cs("openai-compatible", "https://api.openai.com/v1", "n"), false},
		{"anthropic/m", cs("openai-compatible", "https://api.openai.com/v1", "m"), false},
		{"openai/m", cs("openai-compatible", "http://127.0.0.1:1/v1", "m"), false}, // unknown endpoint: strict
		{"anthropic/m", cs("claude", "", "m"), false},                              // plain names are not valid providers
		{"anthropic/m", cs("claude-cli", "", "m"), true},
		{"openai/m", cs("codex", "", "m"), false},
		{"openai/m", cs("opencode-cli", "", "m"), false},
		{"openai/m", cs("codex-cli", "", "m"), true},
	} {
		if err := bindPriceKey(c.key, c.s); (err == nil) != c.ok {
			t.Errorf("%s %+v: %v", c.key, c.s, err)
		}
	}
}

func TestAccountingFailureLeavesOutcomeUnresolved(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: func(n int, in string) runner.Completion {
		if n == 2 {
			worktest.Exec(t, e.runDir, "CREATE TRIGGER fail_money BEFORE INSERT ON ledger WHEN NEW.kind='settle' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END")
		}
		return smart(n, in)
	}}
	o := e.opts(be)
	o.Concurrency = 1
	rep, err := Run(context.Background(), o)
	if err == nil || rep == nil || be.Calls() != 2 {
		t.Fatalf("%+v %v calls=%d", rep, err, be.Calls())
	}
	st, err := artifact.ReadJournal(e.runDir)
	if err != nil {
		t.Fatal(err)
	}
	accepted := 0
	for _, task := range st.Tasks {
		if task.Accepted != "" {
			accepted++
		}
	}
	tot, err := e.totals()
	if err != nil || accepted != 1 || len(st.Dangling()) != 1 || tot.OpenCount != 1 || tot.SettledCount != 1 {
		t.Fatalf("accepted=%d dangling=%d totals=%+v err=%v", accepted, len(st.Dangling()), tot, err)
	}
}

func TestResumeKeepsNonRetryableUnlessOverridden(t *testing.T) {
	e := setup(t, nil)
	be := &fakeBackend{fn: func(int, string) runner.Completion { return httpFail(400, "") }}
	o := e.opts(be)
	Run(context.Background(), o)
	n := be.Calls()
	rep, err := Run(context.Background(), o)
	if err != nil || be.Calls() != n || rep.StoppedNonRetry != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	o.RetryNonRetryable = true
	if _, err := Run(context.Background(), o); err != nil || be.Calls() != n+2 {
		t.Fatalf("override: calls %d", be.Calls())
	}
	s, _ := Summarize(e.runDir)
	if s.NonRetryOverrides != 2 {
		t.Fatalf("%+v", s)
	}
}

func TestResumeCooldownFromJournal(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 30, 0, time.UTC)
	e := &engine{now: func() time.Time { return now }, o: Options{Backoff: []time.Duration{10 * time.Second, 30 * time.Second}}}
	st := artifact.AttemptStarted{StartedAt: "2026-11-08T12:00:00Z"}
	f := artifact.AttemptFinished{ElapsedMS: 5000}
	// ended 12:00:05, now 12:00:30: 25s elapsed, first wait (10s) is over, second (30s) has 5s left
	if d := e.cooldown(f, st, 0); d > 0 {
		t.Fatalf("first wait should be over: %v", d)
	}
	if d := e.cooldown(f, st, 1); d != 5*time.Second {
		t.Fatalf("%v", d)
	}
	if d := e.cooldown(f, st, 7); d != 5*time.Second { // capped at the last step
		t.Fatalf("%v", d)
	}
}

// TestClaudeCLIThroughRunnerConfig drives extract with a claude-cli settings file purely
// through runner/config, using a fake executable: subscription ledger path, price key
// anthropic/claude-haiku-5-5, no USD reservation.
func TestClaudeCLIThroughRunnerConfig(t *testing.T) {
	envelope := func(payload []byte) string {
		return `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":` + string(payload) +
			`,"stop_reason":"end_turn","total_cost_usd":0.0123,"num_turns":2,"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":20},"modelUsage":{"claude-haiku-5-5":{"inputTokens":10}},"permission_denials":[]}`
	}
	c02 := smart(0, `"conv-02"`).Content
	c11 := smart(0, `"conv-11"`).Content
	script := "#!/bin/sh\n" +
		`if [ "$1" = "--version" ]; then echo '2.1.319 (Claude Code)'; exit 0; fi` + "\n" +
		"in=$(cat)\n" +
		`case "$in" in *'"conv-11"'*) cat <<'EOF'` + "\n" + envelope(c11) + "\nEOF\n;;\n*) cat <<'EOF'\n" + envelope(c02) + "\nEOF\n;;\nesac\n"
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e := setup(t, func(f *Freeze) {
		f.PriceKey = "anthropic/claude-haiku-5-5"
		f.Limits.MaxOutputTokens = 0 + 1000
	})
	settings := `{"provider":"claude-cli","binary_path":"` + bin + `","model":"claude-haiku-5-5","model_revision":"alias:claude-haiku-5-5;claude-cli-2.1.319;subscription","schema_mode":"native","timeout":"30s"}`
	os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte(settings), 0o600)
	e.fz.RunnerSettings = fileRef(t, e.dir, "settings.json")
	e.writeFreeze(t)
	o := e.opts(nil) // production config path
	o.AllowHosted = true
	o.Concurrency = 1
	rep, err := Run(context.Background(), o)
	if err != nil || rep.OK != 2 {
		st, _ := artifact.ReadJournal(e.runDir)
		for _, id := range st.Order {
			for _, f := range st.Tasks[id].Finished {
				t.Logf("%s %s http=%v detail=%q", f.Status, f.ErrorCode, f.HTTPStatus, f.DiagnosticDetail)
			}
		}
		t.Fatalf("%+v %v", rep, err)
	}
	tot, _ := e.totals()
	if tot.Subscription.Calls != 2 || tot.Settled != 0 || tot.OpenCount != 0 || tot.Subscription.InputTokens != 260 ||
		tot.Subscription.CLIEquivalentKnown.String() != "0.0246" {
		t.Fatalf("%+v", tot)
	}
	s, _ := Summarize(e.runDir)
	if s.Admitted != 5 || s.Providers["anthropic"].SubscriptionCalls != 2 || s.TotalUnknownCostAtt != 0 || s.BundleErrors != 0 {
		t.Fatalf("%+v", s)
	}
	// without --allow-hosted a CLI backend is refused (it sends text off the machine)
	o2 := e.opts(nil)
	o2.RunDir = filepath.Join(e.dir, "run2")
	if _, err := Run(context.Background(), o2); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("%v", err)
	}
}

// totals keeps the pre-cutover numerical assertions against the actual local DB.
func (e *env) totals() (artifact.Totals, error) {
	v, err := artifact.ReadWorkTotals(e.runDir)
	if err != nil {
		return artifact.Totals{}, err
	}
	t := artifact.Totals{OpenCount: v.OpenCount, SettledCount: v.SettledCount, BreachCount: v.BreachCount, BreachExcess: v.BreachExcess, Subscription: v.Subscription}
	if v.Exposure != nil {
		t.Settled = artifact.Money(v.Exposure.SettledPico)
		t.Open = artifact.Money(v.Exposure.OpenReservePico + v.Exposure.UnknownReservePico)
	}
	return t, nil
}

func TestResumeRefusesMissingWorkDatabaseBeforeDispatch(t *testing.T) {
	e := setup(t, nil)
	if _, err := Run(context.Background(), e.opts(&fakeBackend{fn: smart})); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.runDir, artifact.WorkDBName)); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{fn: smart}
	if _, err := Run(context.Background(), e.opts(be)); !errors.Is(err, artifact.ErrFinancialProtocol) || be.Calls() != 0 {
		t.Fatalf("missing history resumed: %v calls=%d", err, be.Calls())
	}
	if _, err := os.Lstat(filepath.Join(e.runDir, artifact.WorkDBName)); !os.IsNotExist(err) {
		t.Fatal("history silently recreated")
	}
}
