package armdb_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/arm/armtest"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

var ctx = context.Background()

const store = "store-1"

// reserveLog is the recording, dynamic ReserveBound fake: the bound grows with the input
// size and with the profile's max output, and every call is recorded.
type reserveLog struct {
	mu    sync.Mutex
	calls []reserveCall
}

type reserveCall struct {
	profile       string
	input, maxOut int
	pico          int64
}

func (r *reserveLog) bound(profile string, input, maxOut int) (int64, error) {
	pico := int64(input)*10 + int64(maxOut)*100
	r.mu.Lock()
	r.calls = append(r.calls, reserveCall{profile, input, maxOut, pico})
	r.mu.Unlock()
	return pico, nil
}

func (r *reserveLog) snapshot() []reserveCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]reserveCall(nil), r.calls...)
}

// ---- clock ----

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- fake runner.Backend ----

type fakeBackend struct {
	mu      sync.Mutex
	script  []runner.Completion
	calls   int
	gate    chan struct{} // when set, the FIRST call blocks until it is closed
	entered chan struct{} // signalled when the first call is inside Generate
}

func (b *fakeBackend) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", AdapterVersion: "t/1", MaxOutputTokens: 64, JSONSchemaMode: runner.SchemaModeNative}
}

func (b *fakeBackend) Calls() int { b.mu.Lock(); defer b.mu.Unlock(); return b.calls }

func (b *fakeBackend) Generate(_ context.Context, _ runner.Request) runner.Completion {
	b.mu.Lock()
	i := b.calls
	b.calls++
	b.mu.Unlock()
	if i == 0 && b.entered != nil {
		close(b.entered)
	}
	if i == 0 && b.gate != nil {
		<-b.gate
	}
	if i >= len(b.script) {
		return transportFail()
	}
	return b.script[i]
}

func usage() runner.Usage {
	one := int64(1)
	return runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one}
}
func okC(s string) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: []byte(s), Usage: usage()}
}
func transportFail() runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeTransport, Usage: usage()}
}
func refusalC() runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeRefusal, Usage: usage()}
}
func unknownC() runner.Completion {
	return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: usage()}
}
func malformedC() runner.Completion { return okC("this is not json") }

// scripted agent decisions as model payloads
func toolC(name, args string) runner.Completion {
	return okC(fmt.Sprintf(`{"op":"tool","name":%q,"args":%s}`, name, args))
}
func finalC(cited ...string) runner.Completion {
	b, _ := json.Marshal(cited)
	return okC(fmt.Sprintf(`{"op":"final","answer":"x","cited":%s}`, b))
}

// ---- arm wrapper: the Runner needs a real schema ----

type schemaArm struct{ *armtest.ScriptedAgent }

func withSchema(d arm.Decision) arm.Decision {
	if m, ok := d.(arm.ModelRequest); ok {
		m.Schema = []byte(`{"type":"object"}`)
		return m
	}
	return d
}
func (a schemaArm) Begin(in arm.CaseInput) (arm.State, arm.Decision, error) {
	s, d, err := a.ScriptedAgent.Begin(in)
	return s, withSchema(d), err
}
func (a schemaArm) Advance(s arm.State, o arm.Observation) (arm.State, arm.Decision, error) {
	ns, d, err := a.ScriptedAgent.Advance(s, o)
	return ns, withSchema(d), err
}

func item(i int, text string) arm.ToolItem {
	return arm.ToolItem{Target: arm.HandleTarget{Span: &model.SpanRef{EventID: fmt.Sprintf("e%d", i),
		Revision: 1, Start: 0, End: 5, PartSHA256: strings.Repeat("ab", 32)}}, Text: text}
}

// ---- env ----

type opts struct {
	maxTech, n, callsCap int
	stageCap             int64
	script               []runner.Completion
	maxInput             int // arm.Limits.MaxModelInputBytes (0: 1 MiB)
	crashPoint           string
	crashAfter           int
}

type env struct {
	t       *testing.T
	dir     string
	scope   string
	store   *fakeStore
	clk     *clock
	backend *fakeBackend
	tools   *armtest.FakeTools
	crash   *armtest.Crasher
	spec    arm.ArmSpec
	task    arm.TaskKey
	rsv     *reserveLog
	tok     string
	br      *armdb.Bridge
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	if o.n == 0 {
		o.n = 3
	}
	if o.callsCap == 0 {
		o.callsCap = 100
	}
	if o.stageCap == 0 {
		o.stageCap = 1_000_000
	}
	e := &env{t: t, dir: t.TempDir(), scope: "arm-answer-agent-x", rsv: &reserveLog{},
		clk: &clock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}, backend: &fakeBackend{script: o.script},
		task: arm.TaskKey{CaseID: "c1", Cell: "agent-x"}}
	if o.crashPoint != "" {
		e.crash = &armtest.Crasher{Point: o.crashPoint, After: o.crashAfter}
	}
	s, err := newFakeStore(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.store = s
	t.Cleanup(s.close)
	_, err = s.db.EnsureRun(rundb.RunSpec{Scope: e.scope, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		AllocationID: "alloc-1", StageCapPico: o.stageCap, CallsCap: o.callsCap, Billing: rundb.BillingMetered,
		MaxAttempts: 1 + o.maxTech, Retry: []string{"transport"}, Extra: "profile-1"})
	if err != nil {
		t.Fatal(err)
	}
	if o.maxInput == 0 {
		o.maxInput = 1 << 20
	}
	e.spec = arm.ArmSpec{ID: "agent-x", Version: "1", Kind: arm.KindAgent, PolicyConfig: []byte("p"),
		Tools:  []arm.ToolSpec{{Name: "search", ArgsSchema: json.RawMessage(`{}`)}, {Name: "evidence", ArgsSchema: json.RawMessage(`{}`)}},
		Limits: arm.Limits{MaxDecisions: o.n, MaxTechnicalRetriesPerDecision: o.maxTech, MaxToolResultBytes: 100, MaxDeliveredBytes: 1000, MaxModelInputBytes: o.maxInput}}
	e.tools = &armtest.FakeTools{Store: store, Crash: e.crash, Handler: func(call arm.ToolCall) arm.ToolResult {
		return arm.ToolResult{Code: arm.ToolOK, Items: []arm.ToolItem{item(1, "aaaa")}}
	}}
	return e
}

func (e *env) input() arm.CaseInput {
	return arm.CaseInput{CaseID: "c1", StorePin: store, Question: "what?", QueryNow: "2026-01-01"}
}

// bridgeFor builds a bridge for an acquisition token (no Init/Seal).
func (e *env) bridgeFor(tok string) (*armdb.Bridge, error) {
	var hook func(string) error
	if e.crash != nil {
		hook = e.crash.Hit
	}
	return armdb.NewBridge(armdb.Config{Store: e.store, Fence: armdb.WriterFence{Scope: e.scope, Owner: tok},
		Backend: e.backend, Timeout: 5 * time.Second, Now: e.clk.Now, ProfileID: "profile-1",
		ReserveBound: e.rsv.bound, Hook: hook})
}

// open acquires the scope, builds the bridge, runs Init and Seal.
func (e *env) open() *armdb.Bridge {
	e.t.Helper()
	tok, err := e.store.acquire(e.scope, 10*time.Second, e.clk.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	br, err := e.bridgeFor(tok)
	if err != nil {
		e.t.Fatalf("NewBridge: %v", err)
	}
	if err := br.Init(); err != nil {
		e.t.Fatalf("Init: %v", err)
	}
	if err := br.Seal([]armdb.ParentSpec{{Task: e.task, QID: "q-opaque-1"}}); err != nil {
		e.t.Fatalf("Seal: %v", err)
	}
	e.tok, e.br = tok, br
	return br
}

// restart simulates process death + a new acquisition with a fresh token.
func (e *env) restart() *armdb.Bridge {
	e.t.Helper()
	e.store.release(e.scope, e.tok)
	return e.open()
}

func (e *env) exec(br *armdb.Bridge, digest, profile string) *arm.Exec {
	return arm.NewExecutor(arm.ExecConfig{Journal: br.Journal(), Admission: br.Admission(), Model: br.Model(),
		Tools: e.tools, ProfileID: profile, SpecDigest: digest, ParseCitations: armtest.ParseCited})
}

func (e *env) run(br *armdb.Bridge) (arm.Outcome, error) {
	return e.runArm(br, schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}})
}

func (e *env) runArm(br *armdb.Bridge, a arm.Arm) (arm.Outcome, error) {
	return e.exec(br, "digest-1", "profile-1").Run(ctx, a, e.task, e.input())
}

func (e *env) mustRun(br *armdb.Bridge) arm.Outcome {
	e.t.Helper()
	out, err := e.run(br)
	if err != nil {
		e.t.Fatalf("run: %v", err)
	}
	return out
}

func isCrash(err error) bool { return errors.Is(err, armtest.ErrCrash) }

// ---- raw database inspection (separate connection; test-only) ----

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.aux.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *env) exec1(q string, args ...any) {
	e.t.Helper()
	if _, err := e.store.aux.Exec(q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

type attemptInfo struct {
	rundb.AttemptRow
	Reserves, Settles int
}

// attempts lists every attempt of every child task with its ledger row counts.
func (e *env) attempts() []attemptInfo {
	e.t.Helper()
	var out []attemptInfo
	tasks, err := e.store.Tasks(e.scope)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, tk := range tasks {
		as, err := e.store.Attempts(tk.TaskID)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, a := range as {
			out = append(out, attemptInfo{AttemptRow: a,
				Reserves: e.count(`SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind='reserve'`, a.ID),
				Settles:  e.count(`SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind IN ('settle','unknown','reconcile')`, a.ID)})
		}
	}
	return out
}

// oneEffectPerAttempt: exactly one reserve per attempt; a finished attempt has exactly
// one settlement-or-unknown row, a running one has none.
func (e *env) oneEffectPerAttempt() {
	e.t.Helper()
	for _, a := range e.attempts() {
		want := 1
		if a.Status == string(rundb.StateRunning) {
			want = 0
		}
		if a.Reserves != 1 || a.Settles != want {
			e.t.Errorf("attempt %s (%s): reserves=%d settlements=%d, want 1/%d", a.ID, a.Status, a.Reserves, a.Settles, want)
		}
	}
}

func (e *env) children() []rundb.TaskRow {
	e.t.Helper()
	tasks, err := e.store.Tasks(e.scope)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []rundb.TaskRow
	for _, tk := range tasks {
		if tk.Kind == armdb.ChildKind {
			out = append(out, tk)
		}
	}
	return out
}

// snapshot is the CONTENT of every row an invalid or stale actor must not change:
// task, attempt, ledger and all arm tables (lease metadata lives in run and is excluded),
// so an UPDATE of an existing binding, terminal or output is caught, not just row counts.
func (e *env) snapshot() string {
	e.t.Helper()
	var b strings.Builder
	for _, tbl := range []string{"task", "attempt", "ledger", "arm_parent", "arm_obs", "arm_handle", "arm_final"} {
		rows, err := e.store.aux.Query(`SELECT * FROM ` + tbl + ` ORDER BY rowid`)
		if err != nil {
			e.t.Fatalf("snapshot %s: %v", tbl, err)
		}
		cols, _ := rows.Columns()
		b.WriteString("## " + tbl + "\n")
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				e.t.Fatal(err)
			}
			for i, v := range vals {
				fmt.Fprintf(&b, "%s=%v;", cols[i], v)
			}
			b.WriteString("\n")
		}
		rows.Close()
	}
	return b.String()
}

func tableNames(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[n] = true
	}
	return out
}

// unknownReserve sums the reserve held by attempts in the unknown state.
func (e *env) unknownReserve() int64 {
	var n int64
	for _, a := range e.attempts() {
		if a.Status == string(rundb.StateUnknown) {
			n += a.ReservePico
		}
	}
	return n
}
