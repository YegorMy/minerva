package answerexec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/extract"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/internal/retrieval"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

const (
	openaiSettings = `{"provider":"openai-compatible","base_url":"https://api.openai.com/v1","model":"gpt-6-luna","model_revision":"r","temperature":null,"max_output_tokens":16000,"schema_mode":"none","token_limit_param":"","reasoning_effort":"","api_key_env":""}`
	claudeSettings = `{"provider":"claude-cli","model":"claude-haiku-5-5","model_revision":"r","schema_mode":"native"}`
)

type fakeBackend struct {
	mu    sync.Mutex
	calls int
	kind  string
	model string
	fn    func(n int, req runner.Request) runner.Completion
}

func (f *fakeBackend) Profile() runner.Profile {
	k, m := f.kind, f.model
	if k == "" {
		k = "openai-compatible"
	}
	if m == "" {
		m = "gpt-6-luna"
	}
	return runner.Profile{Kind: k, BaseURL: "https://api.openai.com/v1", Model: m, ModelRevision: "r", JSONSchemaMode: runner.SchemaModeNone,
		MaxOutputTokens: 16000, AdapterVersion: "fake"}
}

func (f *fakeBackend) Generate(_ context.Context, req runner.Request) runner.Completion {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	return f.fn(n, req)
}

func (f *fakeBackend) Calls() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func i64(v int64) *int64 { return &v }

func okUsage() runner.Usage {
	return runner.Usage{ProviderRequests: i64(1), InputTokens: i64(2000), OutputTokens: i64(100), CacheReadTokens: i64(0), CacheWriteTokens: i64(0)}
}

func answerJSON(t testing.TB, a harness.Answer) runner.Completion {
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return runner.Completion{Status: runner.StatusOK, Content: b, Usage: okUsage(), ActualModel: "gpt-6-luna-x"}
}

func httpFail(status int) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeHTTPStatus, Usage: runner.Usage{ProviderRequests: i64(1)},
		Diagnostics: runner.Diagnostics{HTTPStatus: status, Detail: "http"}}
}

type env struct {
	t      *testing.T
	dir    string
	runDir string
	snap   *harness.Snapshot
	unit   harness.Unit
	packed harness.Packed
	opts   Options
}

func makeSnapshot(t *testing.T, dir, snapID string) (*harness.Snapshot, harness.Unit, harness.Packed) {
	t.Helper()
	exp := filepath.Join(dir, "export-"+snapID)
	b := artifact.ExportBuild{Suite: artifact.SuiteSynth, SnapshotID: snapID,
		InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: extract.FrozenInputFormatSHA256}}
	text := "The red bridge opens in May."
	h := artifact.SHA256Hex([]byte(text))
	seg := artifact.SegmentBuild{SegmentID: "c1", Canonical: map[string][]byte{h: []byte(text)},
		Aliases: []artifact.Alias{{Alias: "e1", EventID: "e1", Revision: 1, SliceEnd: len(text), CanonicalTextSHA256: h}}}
	seg.WireInput, _ = artifact.MarshalWire(artifact.WireConversation{ConversationID: "c1", ContextID: "c1",
		Events: []artifact.WireEvent{{EventID: "e1", Role: "user", Text: text}}})
	b.Contexts = []artifact.ContextBuild{{ContextID: "c1", FamilyID: "f1", Segments: []artifact.SegmentBuild{seg}}}
	if _, err := artifact.WriteExport(exp, b); err != nil {
		t.Fatal(err)
	}
	snap, err := harness.OpenSnapshot(exp)
	if err != nil {
		t.Fatal(err)
	}
	us, err := snap.RawUnits(context.Background(), []string{"c1"}, retrieval.DefaultProjection())
	if err != nil || len(us) == 0 {
		t.Fatal(err, len(us))
	}
	packed, err := harness.Pack(us[:1], []float64{1}, harness.MaxMemoryBytes)
	if err != nil {
		t.Fatal(err)
	}
	return snap, us[0], packed
}

func setup(t *testing.T) *env {
	t.Helper()
	d := t.TempDir()
	snap, unit, packed := makeSnapshot(t, d, "s1")
	table, err := os.ReadFile("../extract/testdata/price-table.json")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, dir: d, runDir: filepath.Join(d, "run"), snap: snap, unit: unit, packed: packed}
	task := func(id, arm, rep, q string) Task {
		return Task{Key: harness.CaseKey{CaseID: id, Arm: arm, ReplicateID: rep}, Question: q, Packed: packed, ContextIDs: []string{"c1"}, Current: snap}
	}
	fb := &fakeBackend{}
	e.opts = Options{RunDir: e.runDir, FreezeSHA256: strings.Repeat("f", 64), Stage: "w3-answers",
		RunnerSettings: []byte(openaiSettings), ExpectedProfile: fb.Profile(), PriceTable: table, PriceKey: "openai/gpt-6-luna",
		LedgerPath: filepath.Join(d, "ledger.jsonl"), CeilingUSD: "1",
		Tasks:       []Task{task("q1", "A", "r0", "When does it open?"), task("q1", "B", "r0", "When does it open?"), task("q2", "A", "r0", "What color?")},
		MaxAttempts: 3, Timeout: 10 * time.Second, Concurrency: 2, Backoff: []time.Duration{time.Millisecond, 2 * time.Millisecond}}
	return e
}

func (e *env) good() func(int, runner.Request) runner.Completion {
	return func(int, runner.Request) runner.Completion {
		return answerJSON(e.t, harness.Answer{Answer: "In May.", Citations: e.unit.Sources})
	}
}

func (e *env) run(be runner.Backend) (*Report, error) {
	o := e.opts
	o.Backend = be
	return Run(context.Background(), o)
}

func (e *env) ledger() *artifact.Ledger { return artifact.OpenLedger(e.opts.LedgerPath) }

func TestHappyPath(t *testing.T) {
	e := setup(t)
	be := &fakeBackend{fn: e.good()}
	rep, err := e.run(be)
	if err != nil || rep.Accepted != 3 || be.Calls() != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, err := Results(e.runDir)
	if err != nil || len(rs) != 3 {
		t.Fatal(err)
	}
	for i, r := range rs {
		if r.Key != e.opts.Tasks[i].Key || r.Status != StatusAccepted || r.Answer == nil || r.Answer.Answer != "In May." || r.Attempts != 1 ||
			r.AcceptedAttempt == "" || r.AnswerSHA256 == "" || r.Usage.InputTokens == nil {
			t.Fatalf("%d: %+v", i, r)
		}
		if _, ok := r.Cost.Known(); !ok {
			t.Fatalf("cost unknown: %+v", r.Cost)
		}
	}
	tot, _ := e.ledger().Totals()
	if tot.SettledCount != 3 || tot.OpenCount != 0 || tot.Settled == 0 {
		t.Fatalf("%+v", tot)
	}
	s, err := Summarize(e.runDir)
	if err != nil || s.ByStatus[StatusAccepted] != 3 || s.Planned != 3 || s.AttemptsStarted != 3 || s.UnknownCost != 0 {
		t.Fatalf("%+v %v", s, err)
	}
	sb, _ := json.Marshal(s)
	if strings.Contains(string(sb), "May") || strings.Contains(string(sb), "color") {
		t.Fatal("summary leaks text")
	}
	// the run directory never stores the question or the memory text
	filepath.Walk(e.runDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.HasSuffix(p, "output.json") {
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), "When does it open") || strings.Contains(string(b), "red bridge") {
				t.Errorf("%s stores question or memory text", p)
			}
		}
		return nil
	})
	// accepted tasks are never called again
	be2 := &fakeBackend{fn: e.good()}
	rep, err = e.run(be2)
	if err != nil || be2.Calls() != 0 || rep.AlreadyAccepted != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	// private modes
	st, _ := os.Stat(filepath.Join(e.runDir, JournalName))
	if st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestProtocolErrorsAreRecordedAndRetried(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	// uncited, then duplicate citation, then valid
	be := &fakeBackend{fn: func(n int, _ runner.Request) runner.Completion {
		switch n {
		case 1:
			return answerJSON(t, harness.Answer{Answer: "In May.", Citations: []model.SpanRef{}})
		case 2:
			return answerJSON(t, harness.Answer{Answer: "In May.", Citations: append(append([]model.SpanRef{}, e.unit.Sources...), e.unit.Sources...)})
		}
		return answerJSON(t, harness.Answer{Answer: "In May.", Citations: e.unit.Sources})
	}}
	rep, err := e.run(be)
	if err != nil || rep.ProtocolErrors != 2 || rep.Accepted != 1 || be.Calls() != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, _ := Results(e.runDir)
	if rs[0].Status != StatusAccepted || rs[0].ProtocolErrors != 2 || rs[0].ProtocolErrorsByClass[ClassInvalidAnswer] != 1 || rs[0].ProtocolErrorsByClass[ClassDuplicateCitation] != 1 || rs[0].Attempts != 3 {
		t.Fatalf("history of a recovered key must keep its protocol errors: %+v", rs[0])
	}
	st, _ := readJournal(e.runDir, 1<<20)
	var classes []string
	for _, ts := range st.tasks {
		for _, a := range ts.started {
			f := ts.finished[a.AttemptID]
			classes = append(classes, f.Status+"/"+f.ErrorClass)
		}
	}
	if strings.Join(classes, ",") != "protocol_error/invalid_answer,protocol_error/duplicate_citation,accepted/" {
		t.Fatalf("%v", classes)
	}
	// exhausted: all attempts protocol errors -> protocol_error, never an abstention
	e2 := setup(t)
	e2.opts.Tasks = e2.opts.Tasks[:1]
	be2 := &fakeBackend{fn: func(int, runner.Request) runner.Completion {
		return answerJSON(t, harness.Answer{Answer: "x", Citations: []model.SpanRef{}})
	}}
	rep, err = e2.run(be2)
	if err != nil || rep.ProtocolErrors != 3 || rep.Exhausted != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, _ = Results(e2.runDir)
	if rs[0].Status != StatusProtocolError || rs[0].ErrorClass != ClassInvalidAnswer || rs[0].Answer != nil || rs[0].Attempts != 3 {
		t.Fatalf("%+v", rs[0])
	}
	// a runner-level schema violation is a failed attempt, not a protocol error
	e3 := setup(t)
	e3.opts.Tasks = e3.opts.Tasks[:1]
	e3.opts.MaxAttempts = 1
	be3 := &fakeBackend{fn: func(int, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"nope":1}`), Usage: okUsage()}
	}}
	e3.run(be3)
	rs, _ = Results(e3.runDir)
	if rs[0].Status != StatusFailed || rs[0].ErrorClass != "schema_violation" {
		t.Fatalf("%+v", rs[0])
	}
}

// crash leaves a failed attempt and a dangling started row for the first task.
func crash(t *testing.T, e *env) {
	t.Helper()
	e.opts.Tasks = e.opts.Tasks[:1]
	e.opts.Concurrency = 1 // execution policy is part of the run identity
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := &fakeBackend{fn: func(int, runner.Request) runner.Completion {
		cancel()
		return httpFail(500)
	}}
	o := e.opts
	o.Backend = be
	Run(ctx, o)
	st, err := readJournal(e.runDir, 1<<20)
	if err != nil || len(st.tasks) != 1 {
		t.Fatal(err, len(st.tasks))
	}
	for tid, ts := range st.tasks {
		first := ts.started[0]
		aid, _ := attemptID(tid, 1)
		first.AttemptID = aid
		j, err := openJournal(e.runDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.appendStarted(first); err != nil {
			t.Fatal(err)
		}
		j.close()
	}
}

func TestResumeAfterCrashDanglingBecomesUnknown(t *testing.T) {
	e := setup(t)
	crash(t, e)
	// while dangling, the read API reports unknown, not accepted and not silently missing
	rs, err := Results(e.runDir)
	if err != nil || rs[0].Status != StatusUnknown || rs[0].ErrorClass != ClassUnresolvedAfterStop {
		t.Fatalf("%+v %v", rs, err)
	}
	be := &fakeBackend{fn: e.good()}
	rep, err := e.run(be)
	if err != nil || rep.ResolvedDangling != 1 || rep.Accepted != 1 || be.Calls() != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	st, _ := readJournal(e.runDir, 1<<20)
	var got []string
	for _, ts := range st.tasks {
		for _, a := range ts.started {
			f := ts.finished[a.AttemptID]
			got = append(got, f.Status+"/"+f.ErrorClass)
		}
	}
	if strings.Join(got, ",") != "cancelled/cancelled,unknown/unresolved_after_restart,accepted/" {
		t.Fatalf("%v", got)
	}
	// the unknown attempt kept its (conservative) ledger state: nothing is silently released
	rs, _ = Results(e.runDir)
	if rs[0].Status != StatusAccepted || rs[0].Attempts != 3 {
		t.Fatalf("%+v", rs[0])
	}
}

func TestResumeDanglingConsumesAttemptBudget(t *testing.T) {
	e := setup(t)
	e.opts.MaxAttempts = 2
	crash(t, e)
	be := &fakeBackend{fn: e.good()}
	rep, err := e.run(be)
	if err != nil || rep.Exhausted != 1 || be.Calls() != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, _ := Results(e.runDir)
	if rs[0].Status != StatusUnknown {
		t.Fatalf("%+v", rs[0])
	}
}

func TestBackoffLiveAndAcrossResume(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	e.opts.MaxAttempts = 4
	be := &fakeBackend{fn: func(n int, r runner.Request) runner.Completion {
		if n <= 2 {
			return httpFail(429)
		}
		return e.good()(n, r)
	}}
	e.opts.Concurrency = 1
	rep, err := e.run(be)
	if err != nil || rep.Accepted != 1 || rep.Failed != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	diag, _ := os.ReadFile(filepath.Join(e.runDir, DiagName))
	if strings.Count(string(diag), "retry_backoff") != 2 || !strings.Contains(string(diag), `"wait_ms":1`) || !strings.Contains(string(diag), `"wait_ms":2`) {
		t.Fatalf("%s", diag)
	}
	st, _ := readJournal(e.runDir, 1<<20)
	for _, ts := range st.tasks {
		if got := countBackoffs(ts); got != 2 {
			t.Fatalf("ordinal %d", got)
		}
		f := ts.finished[ts.started[0].AttemptID]
		if f.HTTPStatus == nil || *f.HTTPStatus != 429 || f.DiagnosticDetail != "http" {
			t.Fatalf("%+v", f)
		}
	}
	s, _ := Summarize(e.runDir)
	if s.ByHTTPStatus["http_status/429"] != 2 || s.RetryBackoffs != 2 {
		t.Fatalf("%+v", s)
	}
	// resume: the cooldown after the last recorded attempt comes from the journal timestamps
	now := time.Date(2026, 11, 8, 12, 0, 30, 0, time.UTC)
	eng := &engine{now: func() time.Time { return now }, o: Options{Backoff: []time.Duration{10 * time.Second, 30 * time.Second}}}
	if d := eng.cooldown(Finished{ElapsedMS: 5000}, Started{StartedAt: "2026-11-08T12:00:00Z"}, 1); d != 5*time.Second {
		t.Fatalf("%v", d)
	}
	// ordinal survives intervening non-backoff outcomes (429 -> protocol error -> 429)
	ts := &taskState{started: []Started{{AttemptID: "a"}, {AttemptID: "b"}, {AttemptID: "c"}}, finished: map[string]Finished{}}
	h := 429
	ts.finished["a"] = Finished{Status: stFailed, ErrorClass: "http_status", HTTPStatus: &h}
	ts.finished["b"] = Finished{Status: stProtocolError, ErrorClass: ClassInvalidAnswer}
	ts.finished["c"] = Finished{Status: stFailed, ErrorClass: "http_status", HTTPStatus: &h}
	if countBackoffs(ts) != 2 {
		t.Fatal(countBackoffs(ts))
	}
}

func TestClientErrorsStopAndOverrideIsExplicit(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:2]
	be := &fakeBackend{fn: func(int, runner.Request) runner.Completion { return httpFail(400) }}
	if _, err := e.run(be); err != nil {
		t.Fatal(err)
	}
	if be.Calls() != 2 {
		t.Fatalf("400 retried: %d", be.Calls())
	}
	rep, err := e.run(be)
	if err != nil || be.Calls() != 2 || rep.StoppedNonRetry != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	e.opts.RetryNonRetryable = true
	if _, err := e.run(be); err != nil || be.Calls() != 4 {
		t.Fatalf("override: %d", be.Calls())
	}
	diag, _ := os.ReadFile(filepath.Join(e.runDir, DiagName))
	if strings.Count(string(diag), "retry_nonretryable_override") != 2 {
		t.Fatalf("%s", diag)
	}
}

func TestLedgerCeilingBlocksDispatch(t *testing.T) {
	e := setup(t)
	e.opts.CeilingUSD = "0.001"
	be := &fakeBackend{fn: e.good()}
	rep, err := e.run(be)
	if !errors.Is(err, artifact.ErrCeiling) || be.Calls() != 0 || !rep.BudgetBlocked {
		t.Fatalf("%+v %v", rep, err)
	}
	st, _ := readJournal(e.runDir, 1<<20)
	if len(st.tasks) != 0 {
		t.Fatal("attempt_started written without a reservation")
	}
	rs, _ := Results(e.runDir)
	for _, r := range rs {
		if r.Status != StatusUnrun {
			t.Fatalf("%+v", r)
		}
	}
	// other stages share the ceiling
	e2 := setup(t)
	rid, _ := artifact.ReservationID("other", "x")
	if err := e2.ledger().Reserve(artifact.Reservation{ReservationID: rid, Stage: "w2", Provider: "openai", Model: "m", Amount: artifact.MustMoney("0.999")}, artifact.MustMoney("1")); err != nil {
		t.Fatal(err)
	}
	be2 := &fakeBackend{fn: e2.good()}
	if _, err := e2.run(be2); !errors.Is(err, artifact.ErrCeiling) || be2.Calls() != 0 {
		t.Fatalf("%v", err)
	}
}

func TestPlanMismatchRefused(t *testing.T) {
	e := setup(t)
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	mut := map[string]func(o *Options){
		"freeze": func(o *Options) { o.FreezeSHA256 = strings.Repeat("e", 64) },
		"stage":  func(o *Options) { o.Stage = "other" },
		"question": func(o *Options) {
			o.Tasks = append([]Task{}, o.Tasks...)
			o.Tasks[0].Question = "A different question?"
		},
		"drop task": func(o *Options) { o.Tasks = o.Tasks[:2] },
		"key":       func(o *Options) { o.Tasks = append([]Task{}, o.Tasks...); o.Tasks[0].Key.ReplicateID = "r9" },
		"settings": func(o *Options) {
			o.RunnerSettings = []byte(strings.Replace(openaiSettings, `"model_revision":"r"`, `"model_revision":"q"`, 1))
		},
		"ceiling":  func(o *Options) { o.CeilingUSD = "2" },
		"ledger":   func(o *Options) { o.LedgerPath = filepath.Join(e.dir, "other.jsonl") },
		"attempts": func(o *Options) { o.MaxAttempts = 5 },
		"timeout":  func(o *Options) { o.Timeout = time.Second },
		"profile":  func(o *Options) { o.ExpectedProfile.ModelRevision = "z" },
		"price": func(o *Options) {
			o.PriceTable = []byte(strings.Replace(string(o.PriceTable), `"retrieved_at": "2026-11-08"`, `"retrieved_at": "2026-11-09"`, 1))
		},
	}
	for name, m := range mut {
		o := e.opts
		o.Backend = &fakeBackend{fn: e.good()}
		m(&o)
		be := o.Backend.(*fakeBackend)
		if _, err := Run(context.Background(), o); err == nil || be.Calls() != 0 {
			t.Errorf("%s: accepted (err=%v)", name, err)
		}
	}
	// a backend that is a different model than the pinned profile is refused too
	o := e.opts
	o.Backend = &fakeBackend{model: "gpt-6.1-sol", fn: e.good()}
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("different backend model accepted")
	}
	// unchanged options still resume
	if rep, err := e.run(&fakeBackend{fn: e.good()}); err != nil || rep.AlreadyAccepted != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestPriceKeyMustMatchConfiguredModel(t *testing.T) {
	e := setup(t)
	e.opts.PriceKey = "openai/gpt-6.1-sol"
	be := &fakeBackend{fn: e.good()}
	if _, err := e.run(be); err == nil || be.Calls() != 0 || !strings.Contains(err.Error(), "price_key") {
		t.Fatalf("%v", err)
	}
	e.opts.RunnerSettings = []byte(strings.Replace(openaiSettings, "https://api.openai.com/v1", "https://api.example.com/v1", 1))
	e.opts.PriceKey = "openai/gpt-6-luna"
	if _, err := e.run(be); err == nil || be.Calls() != 0 {
		t.Fatalf("unsupported endpoint accepted: %v", err)
	}
	// production path: hosted guard before anything else
	e = setup(t)
	o := e.opts
	if _, err := Run(context.Background(), o); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("%v", err)
	}
}

func TestSubscriptionPath(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:2]
	e.opts.RunnerSettings = []byte(claudeSettings)
	e.opts.PriceKey = "anthropic/claude-haiku-5-5"
	fb := &fakeBackend{kind: "claude-cli", model: "claude-haiku-5-5"}
	e.opts.ExpectedProfile = fb.Profile()
	fb.fn = func(n int, r runner.Request) runner.Completion {
		c := e.good()(n, r)
		c.Diagnostics.Detail = "cli_reported_usd_equivalent=0.0123"
		return c
	}
	e.opts.SubscriptionMaxCalls = 1
	e.opts.Concurrency = 1
	rep, err := e.run(fb)
	if !errors.Is(err, artifact.ErrCallCap) || !rep.BudgetBlocked || rep.Accepted != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	tot, _ := e.ledger().Totals()
	if tot.Subscription.Calls != 1 || tot.Settled != 0 || tot.OpenCount != 0 || tot.Subscription.InputTokens != 2000 || tot.Subscription.CLIEquivalentKnown.String() != "0.0123" {
		t.Fatalf("%+v", tot)
	}
	s, _ := Summarize(e.runDir)
	if s.SubscriptionCalls != 1 || s.UnknownCost != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestLedgerFailureFatalButOutcomeKept(t *testing.T) {
	e := setup(t)
	be := &fakeBackend{fn: func(n int, r runner.Request) runner.Completion {
		if n == 2 {
			os.Rename(e.opts.LedgerPath, e.opts.LedgerPath+".saved")
			os.Mkdir(e.opts.LedgerPath, 0o700)
		}
		return e.good()(n, r)
	}}
	e.opts.Concurrency = 1
	rep, err := e.run(be)
	if err == nil || !strings.Contains(err.Error(), "ledger") || rep == nil {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, _ := Results(e.runDir)
	acc := 0
	for _, r := range rs {
		if r.Status == StatusAccepted {
			acc++
		}
	}
	if acc != 2 || be.Calls() != 2 {
		t.Fatalf("accepted=%d calls=%d", acc, be.Calls())
	}
	s, _ := Summarize(e.runDir)
	if s.AccountingErrors != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestDamagedAcceptedAnswerIsAnError(t *testing.T) {
	e := setup(t)
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	rs, _ := Results(e.runDir)
	os.WriteFile(filepath.Join(e.runDir, "attempts", rs[0].AcceptedAttempt, "output.json"), []byte(`{"answer":"tampered","abstained":false,"citations":[]}`), 0o600)
	if _, err := Results(e.runDir); err == nil {
		t.Fatal("tampered answer read")
	}
	be := &fakeBackend{fn: e.good()}
	if _, err := e.run(be); err == nil || be.Calls() != 0 {
		t.Fatalf("resume accepted a damaged answer: %v", err)
	}
}

func TestReadAPIBoundsAndTornTail(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(filepath.Join(e.runDir, JournalName))
	lim := ResultsLimits{JournalBytes: st.Size(), PlanBytes: 1 << 20, AnswerBytes: 1 << 20}
	if _, err := ResultsWithLimits(e.runDir, lim); err != nil {
		t.Fatal(err)
	}
	lim.JournalBytes--
	if _, err := ResultsWithLimits(e.runDir, lim); !errors.Is(err, artifact.ErrTooLarge) {
		t.Fatalf("%v", err)
	}
	lim = ResultsLimits{JournalBytes: 1 << 20, PlanBytes: 1 << 20, AnswerBytes: 10}
	if _, err := ResultsWithLimits(e.runDir, lim); !errors.Is(err, artifact.ErrTooLarge) {
		t.Fatalf("%v", err)
	}
	// torn tail is a read barrier for Results, repaired by the next Run
	p := filepath.Join(e.runDir, JournalName)
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"schema":"e1-answer-journal/1","type":"attempt_st`)
	f.Close()
	if _, err := Results(e.runDir); err == nil {
		t.Fatal("torn tail read")
	}
	rep, err := e.run(&fakeBackend{fn: e.good()})
	if err != nil || rep.TornTail == nil || rep.AlreadyAccepted != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if _, err := Results(e.runDir); err != nil {
		t.Fatal(err)
	}
}

func TestSymlinkedRunFilesRefused(t *testing.T) {
	for _, name := range []string{RunName, PlanName, JournalName} {
		e := setup(t)
		e.opts.Tasks = e.opts.Tasks[:1]
		if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
			t.Fatal(err)
		}
		real := filepath.Join(t.TempDir(), name)
		os.Rename(filepath.Join(e.runDir, name), real)
		os.Symlink(real, filepath.Join(e.runDir, name))
		be := &fakeBackend{fn: e.good()}
		if _, err := e.run(be); err == nil || be.Calls() != 0 {
			t.Errorf("%s: resume followed a symlink (%v)", name, err)
		}
		if _, err := Results(e.runDir); err == nil {
			t.Errorf("%s: Results followed a symlink", name)
		}
	}
}

func TestCancelledBeforeResultIsUnrun(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := e.opts
	o.Backend = &fakeBackend{fn: e.good()}
	rep, err := Run(ctx, o)
	if err == nil || rep.NotDispatched == 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	rs, err := Results(e.runDir)
	if err != nil || len(rs) != 3 {
		t.Fatal(err)
	}
	for _, r := range rs {
		if r.Status != StatusUnrun {
			t.Fatalf("%+v", r)
		}
	}
}

func TestNoBestOfAcceptedStaysFirst(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	if _, err := e.run(&fakeBackend{fn: func(int, runner.Request) runner.Completion {
		return answerJSON(t, harness.Answer{Abstained: true, Citations: []model.SpanRef{}})
	}}); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{fn: e.good()}
	e.run(be)
	rs, _ := Results(e.runDir)
	if rs[0].Status != StatusAccepted || !rs[0].Answer.Abstained || be.Calls() != 0 {
		t.Fatalf("%+v calls=%d", rs[0], be.Calls())
	}
}

func dirState(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			m[p] = artifact.SHA256Hex(b)
		}
		return nil
	})
	return m
}

func TestVerifiedResultsBindsAndRevalidates(t *testing.T) {
	e := setup(t)
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	before := dirState(t, e.dir)
	rs, err := VerifiedResults(e.opts) // no Backend: nothing is constructed or dispatched
	if err != nil || len(rs) != 3 {
		t.Fatalf("%v", err)
	}
	for _, r := range rs {
		if r.Status != StatusAccepted || r.Answer == nil || r.Answer.Answer != "In May." {
			t.Fatalf("%+v", r)
		}
	}
	after := dirState(t, e.dir)
	if len(before) != len(after) {
		t.Fatal("VerifiedResults created files")
	}
	for p, h := range before {
		if after[p] != h {
			t.Fatalf("VerifiedResults modified %s", p)
		}
	}
	// binding: any difference from the run is a plan mismatch
	for name, mut := range map[string]func(o *Options){
		"freeze": func(o *Options) { o.FreezeSHA256 = strings.Repeat("e", 64) },
		"settings": func(o *Options) {
			o.RunnerSettings = []byte(strings.Replace(openaiSettings, `"model_revision":"r"`, `"model_revision":"q"`, 1))
		},
		"profile":  func(o *Options) { o.ExpectedProfile.ModelRevision = "z" },
		"tasks":    func(o *Options) { o.Tasks = o.Tasks[:2] },
		"question": func(o *Options) { o.Tasks = append([]Task{}, o.Tasks...); o.Tasks[1].Question = "Other?" },
	} {
		o := e.opts
		mut(&o)
		if _, err := VerifiedResults(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// integrity-only Results accepts a journal-consistent but no-longer-valid stored answer;
	// VerifiedResults and resume reject it
	first := rs[0].AcceptedAttempt
	out := filepath.Join(e.runDir, "attempts", first, "output.json")
	old, _ := os.ReadFile(out)
	bad := []byte(`{"answer":"In May.","abstained":false,"citations":[]}`)
	os.WriteFile(out, bad, 0o600)
	jp := filepath.Join(e.runDir, JournalName)
	j, _ := os.ReadFile(jp)
	os.WriteFile(jp, []byte(strings.Replace(string(j), artifact.SHA256Hex(old), artifact.SHA256Hex(bad), 1)), 0o600)
	if _, err := Results(e.runDir); err == nil {
		// Results decodes the envelope only; an uncited answer is still a well-formed envelope
		t.Log("Results is integrity-only")
	}
	if _, err := VerifiedResults(e.opts); err == nil {
		t.Fatal("answer failing Validate was verified")
	}
	be := &fakeBackend{fn: e.good()}
	if _, err := e.run(be); err == nil || be.Calls() != 0 {
		t.Fatalf("resume trusted an answer that fails Validate: %v", err)
	}
}

func TestVerifiedResultsDetectsChangedSnapshot(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	// same text and payload under another snapshot id: the plan identity changes
	snap2, _, _ := makeSnapshot(t, t.TempDir(), "s2")
	o := e.opts
	o.Tasks = append([]Task{}, o.Tasks...)
	o.Tasks[0].Current = snap2
	if _, err := VerifiedResults(o); err == nil {
		t.Fatal("different snapshot accepted")
	}
}

func TestVerifiedResultsBindsStartedFingerprint(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	st, _ := readJournal(e.runDir, 1<<20)
	var fp string
	for _, ts := range st.tasks {
		fp = ts.started[0].Fingerprint
	}
	jp := filepath.Join(e.runDir, JournalName)
	j, _ := os.ReadFile(jp)
	os.WriteFile(jp, []byte(strings.Replace(string(j), fp, strings.Repeat("0", 64), 1)), 0o600)
	if _, err := VerifiedResults(e.opts); err == nil {
		t.Fatal("a stored result whose started fingerprint differs from the recomputed one was verified")
	}
}

func TestJournalRowsBoundToPlanAndRun(t *testing.T) {
	type mut struct {
		field  string
		to     any
		inCost bool
	}
	for _, m := range []mut{
		{"task_id", strings.Repeat("1", 64), false}, {"attempt_id", "a-forged", false}, {"case_id", "forged", false}, {"arm", "Z", false},
		{"replicate_id", "r9", false}, {"fingerprint", strings.Repeat("2", 64), false}, {"payload_sha256", strings.Repeat("3", 64), false},
		{"request_sha256", strings.Repeat("4", 64), false}, {"config_sha256", strings.Repeat("5", 64), false},
		{"model", "forged-model", false}, {"provider", "forged", false}, {"price_table_sha256", strings.Repeat("6", 64), true},
	} {
		e := setup(t)
		e.opts.Tasks = e.opts.Tasks[:1]
		if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
			t.Fatal(err)
		}
		jp := filepath.Join(e.runDir, JournalName)
		raw, _ := os.ReadFile(jp)
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		done := false
		for i, l := range lines {
			var row map[string]any
			json.Unmarshal([]byte(l), &row)
			target := row
			if m.inCost {
				c, _ := row["cost"].(map[string]any)
				target = c
			}
			if _, ok := target[m.field]; ok && !done {
				target[m.field] = m.to
				b, _ := json.Marshal(row)
				lines[i] = string(b)
				done = true
			}
		}
		if !done {
			t.Fatalf("%s absent", m.field)
		}
		os.WriteFile(jp, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
		if _, err := VerifiedResults(e.opts); err == nil {
			t.Errorf("%s: tampered row verified", m.field)
		}
		be := &fakeBackend{fn: e.good()}
		if _, err := e.run(be); err == nil || be.Calls() != 0 {
			t.Errorf("%s: resume accepted a tampered row (%v)", m.field, err)
		}
	}
}

func TestExecutionPolicyIsRunIdentity(t *testing.T) {
	e := setup(t)
	if _, err := e.run(&fakeBackend{fn: e.good()}); err != nil {
		t.Fatal(err)
	}
	o := e.opts
	o.Concurrency = 3
	if _, err := VerifiedResults(o); err == nil {
		t.Fatal("changed concurrency accepted")
	}
	o = e.opts
	o.Backoff = nil // defaults are a different effective schedule than the test's
	if _, err := VerifiedResults(o); err == nil {
		t.Fatal("changed backoff accepted")
	}
}

func TestTerminalRowPrecedesLedgerWrite(t *testing.T) {
	e := setup(t)
	e.opts.Tasks = e.opts.Tasks[:1]
	// make the ledger unusable before the first settle: the attempt must still be terminal in the journal
	be := &fakeBackend{fn: func(n int, r runner.Request) runner.Completion {
		os.Rename(e.opts.LedgerPath, e.opts.LedgerPath+".saved")
		os.Mkdir(e.opts.LedgerPath, 0o700)
		return e.good()(n, r)
	}}
	_, err := e.run(be)
	if err == nil {
		t.Fatal("ledger failure ignored")
	}
	rs, rerr := Results(e.runDir)
	if rerr != nil || rs[0].Status != StatusAccepted {
		t.Fatalf("terminal row missing after ledger failure: %+v %v", rs, rerr)
	}
	// the reservation stays open in the saved ledger (conservative)
	tot, _ := artifact.OpenLedger(e.opts.LedgerPath + ".saved").Totals()
	if tot.OpenCount != 1 || tot.Settled != 0 {
		t.Fatalf("%+v", tot)
	}
}
