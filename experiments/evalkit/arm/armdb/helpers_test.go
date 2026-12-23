package armdb_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armtest"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

var ctx = context.Background()

// testLimits: MaxOutputTokens equals the fake backend profile's.
var testLimits = runner.Limits{MaxInputBytes: runner.MaxInputBytesCap, MaxOutputBytes: 1 << 16, MaxOutputTokens: 64}

const store = "store-1"

// reserveLog is the recording ReserveBound fake: the bound grows with the input size.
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

// ---- fake runner.Backend: records which child task/attempt each call served ----

type backendCall struct{ task, attempt string }

type fakeBackend struct {
	mu     sync.Mutex
	script []runner.Completion
	ids    []backendCall
}

func (b *fakeBackend) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", AdapterVersion: "t/1", MaxOutputTokens: 64, JSONSchemaMode: runner.SchemaModeNative}
}

func (b *fakeBackend) Calls() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.ids) }

func (b *fakeBackend) Generate(_ context.Context, r runner.Request) runner.Completion {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := len(b.ids)
	b.ids = append(b.ids, backendCall{r.TaskID, r.AttemptID})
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
func unknownC() runner.Completion {
	return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: usage()}
}
func malformedC() runner.Completion { return okC("this is not json") }

func toolC(name, args string) runner.Completion {
	return okC(fmt.Sprintf(`{"op":"tool","name":%q,"args":%s}`, name, args))
}
func finalC(cited ...string) runner.Completion {
	b, _ := json.Marshal(cited)
	return okC(fmt.Sprintf(`{"op":"final","answer":"x","cited":%s}`, b))
}

// ---- arm wrappers: the Runner needs a real schema ----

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
		Revision: 1, Start: 0, End: 5}}, Text: text}
}

// specDigest stands in for the real canonical digest of the full ArmSpec (limits included).
func specDigest(s arm.ArmSpec) string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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
	scope   string
	db      *rundb.DB
	dir     string
	backend *fakeBackend
	tools   *armtest.FakeTools
	crash   *armtest.Crasher
	rsv     *reserveLog
	spec    arm.ArmSpec
	task    arm.TaskKey
	br      *armdb.Bridge
	price   *pricetable.Table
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
	if o.maxInput == 0 {
		o.maxInput = 1 << 20
	}
	e := &env{t: t, scope: "arm-answer-agent-x", rsv: &reserveLog{}, backend: &fakeBackend{script: o.script},
		task: arm.TaskKey{CaseID: "c1", Cell: "agent-x"}}
	// Synthetic prices: one input and one output token (see usage()) cost 3+7 = 10 pico.
	doc := fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates",`+
		`"rates":{"input":3000000,"output":7000000,"cache_read":3000000,"cache_write":3000000},`+
		`"reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}]}`,
		model.RunnerProfileDigest(e.backend.Profile()))
	price, err := pricetable.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	e.price = price
	if o.crashPoint != "" {
		e.crash = &armtest.Crasher{Point: o.crashPoint, After: o.crashAfter}
	}
	e.dir = t.TempDir()
	db, err := rundb.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.db = db
	t.Cleanup(func() { db.Close() })
	if _, err := db.EnsureRun(rundb.RunSpec{Scope: e.scope, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		StageCapPico: o.stageCap, CallsCap: o.callsCap, Billing: rundb.BillingMetered,
		MaxAttempts: 1 + o.maxTech, Retry: []string{"transport"}, Extra: "profile-1"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(e.scope, "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.spec = arm.ArmSpec{ID: "agent-x", Version: "1", Kind: arm.KindAgent, PolicyConfig: []byte("p"),
		Tools: []arm.ToolSpec{{Name: "search", ArgsSchema: json.RawMessage(`{}`)}, {Name: "evidence", ArgsSchema: json.RawMessage(`{}`)}},
		Limits: arm.Limits{MaxDecisions: o.n, MaxTechnicalRetriesPerDecision: o.maxTech, MaxToolResultBytes: 100,
			MaxDeliveredBytes: 1000, MaxModelInputBytes: o.maxInput}}
	e.tools = &armtest.FakeTools{Store: store, Crash: e.crash, Handler: func(arm.ToolCall) arm.ToolResult {
		return arm.ToolResult{Code: arm.ToolOK, Items: []arm.ToolItem{item(1, "aaaa")}}
	}}
	return e
}

func (e *env) input() arm.CaseInput {
	return arm.CaseInput{CaseID: "c1", StorePin: store, Question: "what?", QueryNow: "2026-01-01"}
}

// open builds a bridge over the db, runs Init and Seal. Calling it again simulates a
// restart: a new bridge over the same storage, no in-memory state.
func (e *env) open() *armdb.Bridge {
	e.t.Helper()
	var hook func(string) error
	if e.crash != nil {
		hook = e.crash.Hit
	}
	br, err := armdb.NewBridge(armdb.Config{DB: e.db, Scope: e.scope, Backend: e.backend, Timeout: 5 * time.Second,
		Now: time.Now, ProfileID: "profile-1", Price: e.price, Limits: testLimits, ReserveBound: e.rsv.bound, Hook: hook})
	if err != nil {
		e.t.Fatalf("NewBridge: %v", err)
	}
	if err := br.Init(); err != nil {
		e.t.Fatalf("Init: %v", err)
	}
	if err := br.Seal([]armdb.ParentSpec{{Task: e.task, QID: "q-opaque-1"}}); err != nil {
		e.t.Fatalf("Seal: %v", err)
	}
	e.br = br
	return br
}

func (e *env) exec(br *armdb.Bridge, digest, profile string) *arm.Exec {
	return arm.NewExecutor(arm.ExecConfig{Journal: br.Journal(), Admission: br.Admission(), Model: br.Model(),
		Tools: e.tools, ProfileID: profile, SpecDigest: digest, ParseCitations: armtest.ParseCited})
}

func (e *env) run(br *armdb.Bridge) (arm.Outcome, error) {
	return e.runArm(br, schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}})
}

func (e *env) runArm(br *armdb.Bridge, a arm.Arm) (arm.Outcome, error) {
	return e.exec(br, specDigest(a.Spec()), "profile-1").Run(ctx, a, e.task, e.input())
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

// ---- raw database inspection ----

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	err := e.db.WithTx(func(tx *sql.Tx) error { return tx.QueryRow(q, args...).Scan(&n) })
	if err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *env) exec1(q string, args ...any) {
	e.t.Helper()
	err := e.db.WithTx(func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err })
	if err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *env) children() []rundb.TaskRow {
	e.t.Helper()
	tasks, err := e.db.Tasks(e.scope)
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

type attemptInfo struct {
	rundb.AttemptRow
	Reserves, Settles int
}

// attempts lists every attempt with its ledger row counts. The order is NOT
// chronological: bind assertions to ids recorded by the backend (e.byCall).
func (e *env) attempts() []attemptInfo {
	e.t.Helper()
	var out []attemptInfo
	for _, tk := range e.children() {
		as, err := e.db.Attempts(tk.TaskID)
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

// byCall returns the attempt row that served the i-th backend call.
func (e *env) byCall(i int) attemptInfo {
	e.t.Helper()
	id := e.backend.ids[i].attempt
	for _, a := range e.attempts() {
		if a.ID == id {
			return a
		}
	}
	e.t.Fatalf("no attempt row for backend call %d (%s)", i, id)
	return attemptInfo{}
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

// snapshot is the CONTENT of every row a rejected resume must not change (task, attempt,
// ledger and the arm tables), so an UPDATE of an existing binding or terminal is caught,
// not just a row count.
func (e *env) snapshot() string {
	e.t.Helper()
	var b strings.Builder
	err := e.db.WithTx(func(tx *sql.Tx) error {
		for _, tbl := range []string{"task", "attempt", "ledger", "arm_parent", "arm_obs", "arm_handle", "arm_final"} {
			rows, err := tx.Query(`SELECT * FROM ` + tbl + ` ORDER BY rowid`)
			if err != nil {
				return err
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
					rows.Close()
					return err
				}
				for i, v := range vals {
					fmt.Fprintf(&b, "%s=%v;", cols[i], v)
				}
				b.WriteString("\n")
			}
			rows.Close()
		}
		return nil
	})
	if err != nil {
		e.t.Fatalf("snapshot: %v", err)
	}
	return b.String()
}

func tableNames(t *testing.T, db *rundb.DB) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := db.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			out[n] = true
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
