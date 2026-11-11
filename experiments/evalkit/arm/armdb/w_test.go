package armdb_test

import (
	"bytes"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/arm/armtest"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/runner"
)

// baseScript: model(step 0) -> tool search (step 1) -> model(step 2) -> final citing h1.
func baseScript() []runner.Completion {
	return []runner.Completion{toolC("search", `{}`), finalC("h1")}
}

// Fixture sanity: the schema used for every request must be accepted by the Runner.
func TestFixtureSchemaCompiles(t *testing.T) {
	if _, err := runner.CompileSchema([]byte(`{"type":"object"}`)); err != nil {
		t.Fatal(err)
	}
}

// W01: G3 open/read never creates arm tables; the arm path creates them only through the
// opt-in extension, and leaves every legacy table untouched.
func TestW01_G3OpenCreatesNoArmTables(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	legacy := func() string {
		rows, err := e.store.aux.Query(`SELECT name, sql FROM sqlite_master WHERE name NOT LIKE 'arm_%' AND name!='evalkit_extension' AND sql IS NOT NULL ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var n, s string
			if err := rows.Scan(&n, &s); err != nil {
				t.Fatal(err)
			}
			b.WriteString(n + "|" + s + "\n")
		}
		return b.String()
	}
	beforeLegacy := legacy()
	ro, err := rundb.OpenReadOnly(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	ro.Close()
	for n := range tableNames(t, e.store.aux) {
		if strings.HasPrefix(n, "arm_") || n == "evalkit_extension" {
			t.Fatalf("G3 open/read created %s", n)
		}
	}

	e.open()
	names := tableNames(t, e.store.aux)
	for _, n := range []string{"arm_parent", "arm_obs", "arm_handle", "arm_final", "evalkit_extension"} {
		if !names[n] {
			t.Errorf("opt-in Init did not create %s", n)
		}
	}
	if legacy() != beforeLegacy {
		t.Error("legacy table DDL changed")
	}
	if e.count(`SELECT COUNT(*) FROM evalkit_extension WHERE name=? AND version=?`, armdb.ExtName, armdb.ExtVersion) != 1 {
		t.Error("extension not registered once")
	}
	if err := e.br.Init(); err != nil { // identical tuple is a no-op
		t.Errorf("second Init: %v", err)
	}
	if e.count(`SELECT COUNT(*) FROM arm_parent`) != 1 {
		t.Error("Seal must create exactly the scheduled parents")
	}
	if err := e.br.Seal([]armdb.ParentSpec{{Task: e.task, QID: "q-opaque-1"}}); err != nil || e.count(`SELECT COUNT(*) FROM arm_parent`) != 1 {
		t.Errorf("Seal not idempotent: %v", err)
	}
}

// W02: the initial identity pin precedes every paid effect.
func TestW02_InitialIdentityPinBeforePayment(t *testing.T) {
	e := newEnv(t, opts{script: baseScript(), crashPoint: "bridge.after_admit"})
	br := e.open()
	if _, err := e.run(br); !isCrash(err) {
		t.Fatalf("want crash after admit, got %v", err)
	}
	// The child step was registered and admitted (pending), no model call happened yet.
	if len(e.children()) != 1 || e.backend.Calls() != 0 {
		t.Fatalf("children=%d calls=%d", len(e.children()), e.backend.Calls())
	}
	before := e.snapshot()
	br2 := e.restart()
	cases := map[string]func() (arm.Outcome, error){
		"changed spec digest": func() (arm.Outcome, error) {
			return e.exec(br2, "digest-2", "profile-1").Run(ctx, schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}, e.task, e.input())
		},
		"changed profile": func() (arm.Outcome, error) {
			return e.exec(br2, "digest-1", "profile-2").Run(ctx, schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}, e.task, e.input())
		},
		"changed input": func() (arm.Outcome, error) {
			in := e.input()
			in.Question = "other?"
			return e.exec(br2, "digest-1", "profile-1").Run(ctx, schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}, e.task, in)
		},
		"changed limits with matching new digest": func() (arm.Outcome, error) {
			s := e.spec
			s.Limits.MaxDecisions++
			return e.exec(br2, "digest-3", "profile-1").Run(ctx, schemaArm{&armtest.ScriptedAgent{ArmSpec: s}}, e.task, e.input())
		},
		"actual request differs from the registered child": func() (arm.Outcome, error) {
			a := &instructionDrift{schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}}
			return e.exec(br2, "digest-1", "profile-1").Run(ctx, a, e.task, e.input())
		},
	}
	for name, run := range cases {
		out, err := run()
		if err != nil || out.Code != arm.OutcomeDrift {
			t.Errorf("%s: code=%s err=%v (want drift before payment)", name, out.Code, err)
		}
		if e.backend.Calls() != 0 {
			t.Errorf("%s: paid call made", name)
		}
	}
	if e.snapshot() != before {
		t.Error("a rejected resume mutated storage (new reserve, attempt, task or terminal)")
	}
}

// instructionDrift keeps the same spec and inputs but builds a different actual request.
type instructionDrift struct{ schemaArm }

func (a *instructionDrift) Begin(in arm.CaseInput) (arm.State, arm.Decision, error) {
	s, d, err := a.schemaArm.Begin(in)
	if m, ok := d.(arm.ModelRequest); ok {
		m.Instructions = "changed instructions"
		d = m
	}
	return s, d, err
}

// W03: at most one payment and one settlement per attempt across every crash point; no
// resend of a running attempt; transport retries exactly as allowed; protocol is not retried.
func TestW03_CrashPointsOneEffectPerAttempt(t *testing.T) {
	cases := []struct {
		point            string
		after            int
		want             arm.TerminalOutcome
		calls, attempts  int
		unknownReserved  bool
		extraToolDispatc bool
	}{
		{"bridge.after_admit", 0, arm.OutcomeUnknown, 0, 1, true, false},
		{"bridge.before_finish", 0, arm.OutcomeUnknown, 1, 1, true, false},
		{"bridge.after_finish", 0, arm.OutcomeFinal, 2, 2, false, false},
		{"journal.commit_model_before", 0, arm.OutcomeFinal, 2, 2, false, false},
		{"journal.commit_model_after", 0, arm.OutcomeFinal, 2, 2, false, false},
		{"tools.after_dispatch", 0, arm.OutcomeFinal, 2, 2, false, true},
		{"journal.commit_tool_before", 0, arm.OutcomeFinal, 2, 2, false, true},
		{"journal.commit_tool_after", 0, arm.OutcomeFinal, 2, 2, false, false},
		{"bridge.after_admit", 1, arm.OutcomeUnknown, 1, 2, true, false},
		{"bridge.before_finish", 1, arm.OutcomeUnknown, 2, 2, true, false},
		{"bridge.after_finish", 1, arm.OutcomeFinal, 2, 2, false, false},
	}
	for _, c := range cases {
		t.Run(c.point+"#"+strconv.Itoa(c.after), func(t *testing.T) {
			e := newEnv(t, opts{script: baseScript(), crashPoint: c.point, crashAfter: c.after})
			if _, err := e.run(e.open()); !isCrash(err) {
				t.Fatalf("want crash, got %v", err)
			}
			br := e.restart()
			out := e.mustRun(br)
			if out.Code != c.want || e.backend.Calls() != c.calls || len(e.attempts()) != c.attempts {
				t.Errorf("code=%s calls=%d attempts=%d; want %s/%d/%d", out.Code, e.backend.Calls(), len(e.attempts()), c.want, c.calls, c.attempts)
			}
			e.oneEffectPerAttempt()
			ex, _ := e.store.Exposure(e.scope)
			if want := e.unknownReserve(); c.unknownReserved && (want == 0 || ex.UnknownReservePico != want) {
				t.Errorf("unknown reserve %d, want %d held", ex.UnknownReservePico, want)
			}
			if !c.unknownReserved && ex.UnknownReservePico != 0 {
				t.Errorf("unexpected unknown reserve %d", ex.UnknownReservePico)
			}
			// A further restart never resends and never reserves again.
			snap, calls := e.snapshot(), e.backend.Calls()
			again := e.mustRun(e.restart())
			if again.Code != out.Code || e.backend.Calls() != calls || e.snapshot() != snap {
				t.Errorf("rerun changed state: %s calls=%d", again.Code, e.backend.Calls())
			}
		})
	}
}

func TestW03_RetriesTransportOnlyAndRestoredFromStorage(t *testing.T) {
	cases := []struct {
		name            string
		o               opts
		want            arm.TerminalOutcome
		calls, attempts int
	}{
		{"transport twice then ok", opts{maxTech: 2, script: []runner.Completion{transportFail(), transportFail(), toolC("search", `{}`), finalC("h1")}}, arm.OutcomeFinal, 4, 4},
		{"retries exhausted", opts{maxTech: 1, script: []runner.Completion{transportFail(), transportFail(), toolC("search", `{}`)}}, arm.OutcomeFailed, 2, 2},
		{"protocol error is not retried", opts{maxTech: 3, script: []runner.Completion{malformedC(), toolC("search", `{}`)}}, arm.OutcomeProtocolError, 1, 1},
		{"refusal is not retried", opts{maxTech: 3, script: []runner.Completion{refusalC(), toolC("search", `{}`)}}, arm.OutcomeFailed, 1, 1},
		{"unknown is not retried", opts{maxTech: 3, script: []runner.Completion{unknownC(), toolC("search", `{}`)}}, arm.OutcomeUnknown, 1, 1},
		{"crash between finish and RecordFailure, one retry allowed", opts{maxTech: 1, script: []runner.Completion{transportFail(), toolC("search", `{}`), finalC("h1")}, crashPoint: "bridge.after_finish"}, arm.OutcomeFinal, 3, 3},
		{"crash between finish and RecordFailure, no retry allowed", opts{maxTech: 0, script: []runner.Completion{transportFail(), toolC("search", `{}`), finalC("h1")}, crashPoint: "bridge.after_finish"}, arm.OutcomeFailed, 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, c.o)
			br := e.open()
			out, err := e.run(br)
			if c.o.crashPoint != "" {
				if !isCrash(err) {
					t.Fatalf("want crash, got %v", err)
				}
				out, err = e.run(e.restart())
			}
			if err != nil || out.Code != c.want || e.backend.Calls() != c.calls || len(e.attempts()) != c.attempts {
				t.Errorf("code=%s err=%v calls=%d attempts=%d; want %s/%d/%d", out.Code, err, e.backend.Calls(), len(e.attempts()), c.want, c.calls, c.attempts)
			}
			e.oneEffectPerAttempt()
			for _, a := range e.attempts() {
				if a.N > 1+c.o.maxTech {
					t.Errorf("attempt %s exceeds 1+MaxTechnicalRetries", a.ID)
				}
			}
		})
	}
}

// W04: tool replay verifies bytes, SHA, pins, targets and cursors; a re-dispatch happens
// only against the same immutable store identity.
func TestW04_ToolReplayAndRedispatch(t *testing.T) {
	t.Run("redispatch after crash on the same store identity", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), crashPoint: "tools.after_dispatch"})
		if _, err := e.run(e.open()); !isCrash(err) {
			t.Fatalf("want crash, got %v", err)
		}
		out := e.mustRun(e.restart())
		if out.Code != arm.OutcomeFinal || len(e.tools.Dispatched) != 2 || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Errorf("code=%s dispatched=%d obs=%d", out.Code, len(e.tools.Dispatched), e.count(`SELECT COUNT(*) FROM arm_obs`))
		}
	})
	t.Run("redispatch on a different store identity is drift", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), crashPoint: "tools.after_dispatch"})
		if _, err := e.run(e.open()); !isCrash(err) {
			t.Fatalf("want crash, got %v", err)
		}
		e.tools.Store = "store-2"
		out := e.mustRun(e.restart())
		if out.Code != arm.OutcomeDrift || e.count(`SELECT COUNT(*) FROM arm_obs`) != 0 {
			t.Errorf("code=%s obs=%d", out.Code, e.count(`SELECT COUNT(*) FROM arm_obs`))
		}
	})
	tamper := map[string]string{
		"result bytes":   `UPDATE arm_obs SET result=X'58585858'`,
		"result sha":     `UPDATE arm_obs SET result_sha='00'`,
		"result code":    `UPDATE arm_obs SET code='no_hit'`,
		"store identity": `UPDATE arm_obs SET store_identity='other'`,
		"delivered":      `UPDATE arm_obs SET delivered_bytes=delivered_bytes+1`,
		"handle target":  `UPDATE arm_handle SET target_json=replace(target_json,'"e1"','"e9"')`,
	}
	for name, q := range tamper {
		t.Run("tampered "+name, func(t *testing.T) {
			e := newEnv(t, opts{script: baseScript()})
			br := e.open()
			if out := e.mustRun(br); out.Code != arm.OutcomeFinal {
				t.Fatalf("setup: %s", out.Code)
			}
			e.exec1(q)
			calls, disp := e.backend.Calls(), len(e.tools.Dispatched)
			out := e.mustRun(e.restart())
			if out.Code != arm.OutcomeDrift || e.backend.Calls() != calls || len(e.tools.Dispatched) != disp {
				t.Errorf("code=%s calls=%d dispatched=%d", out.Code, e.backend.Calls(), len(e.tools.Dispatched))
			}
		})
	}
}

// W05: a late result of the old owner is not committed (ErrLeaseLost).
func TestW05_LateResultOfOldOwnerIsNotCommitted(t *testing.T) {
	t.Run("late model result", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		e.backend.gate, e.backend.entered = make(chan struct{}), make(chan struct{})
		brA := e.open()
		done := make(chan error, 1)
		go func() { _, err := e.run(brA); done <- err }()
		<-e.backend.entered
		e.clk.Advance(time.Minute) // A's lease expires; B takes over
		e.tok = ""
		tokB, err := e.store.acquire(e.scope, 10*time.Second, e.clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		brB, err := e.bridgeFor(tokB)
		if err != nil {
			t.Fatal(err)
		}
		e.tok, e.br = tokB, brB
		outB := e.mustRun(brB)
		if outB.Code != arm.OutcomeUnknown { // A's attempt was running: recovered, never resent
			t.Fatalf("B outcome %s", outB.Code)
		}
		snap := e.snapshot()
		close(e.backend.gate) // A's late result now arrives
		if err := <-done; !errors.Is(err, armdb.ErrLeaseLost) {
			t.Fatalf("old owner's late result: %v, want ErrLeaseLost", err)
		}
		if e.snapshot() != snap {
			t.Error("late result of the old owner wrote something (accepted, selected, settled or late evidence)")
		}
		as := e.attempts()
		if len(as) != 1 || as[0].Status != string(rundb.StateUnknown) || as[0].LateResultSHA != "" {
			t.Errorf("attempts %+v", as)
		}
	})
	t.Run("late tool result", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		gate, entered := make(chan struct{}), make(chan struct{})
		e.tools.Handler = func(call arm.ToolCall) arm.ToolResult {
			if len(e.tools.Dispatched) == 1 { // first dispatch only
				close(entered)
				<-gate
			}
			return arm.ToolResult{Code: arm.ToolOK, Items: []arm.ToolItem{item(1, "aaaa")}}
		}
		brA := e.open()
		done := make(chan error, 1)
		go func() { _, err := e.run(brA); done <- err }()
		<-entered
		e.clk.Advance(time.Minute)
		tokB, err := e.store.acquire(e.scope, 10*time.Second, e.clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		brB, err := e.bridgeFor(tokB)
		if err != nil {
			t.Fatal(err)
		}
		e.tok, e.br = tokB, brB
		outB := e.mustRun(brB) // replays the model step, re-dispatches the same tool, finishes
		close(gate)
		if err := <-done; !errors.Is(err, armdb.ErrLeaseLost) {
			t.Fatalf("old owner's late tool commit: %v, want ErrLeaseLost", err)
		}
		if outB.Code != arm.OutcomeFinal || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Errorf("B: code=%s obs=%d (exactly one committed tool observation)", outB.Code, e.count(`SELECT COUNT(*) FROM arm_obs`))
		}
	})
}

// transformArm makes the Final envelope a TRANSFORMATION of the last decision payload, so
// the export must return the final envelope bytes, not the child output.
type transformArm struct{ schemaArm }

func (a transformArm) Advance(st arm.State, o arm.Observation) (arm.State, arm.Decision, error) {
	ns, d, err := a.schemaArm.Advance(st, o)
	if f, ok := d.(arm.Final); ok {
		f.Answer = append(append([]byte(`{"op":"envelope","cited":["h1"],"wrapped":`), f.Answer...), '}')
		f.Cited = nil
		d = f
	}
	return ns, d, err
}

// W06: the final parent output is separate from the selected child decision (own arm_final
// row, no parent task or attempt); export sees finalized parents only; finalize is
// idempotent and a conflicting finalize is drift.
func TestW06_FinalParentSeparateAndExport(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	br := e.open()
	out, err := e.runArm(br, transformArm{schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}})
	if err != nil || out.Code != arm.OutcomeFinal {
		t.Fatalf("%v %v", out.Code, err)
	}
	if recs, err := armdb.Export(e.store, e.scope); err != nil || len(recs) != 0 {
		t.Fatalf("export before finalize: %v %v (intermediate decisions are not answers)", recs, err)
	}
	if err := br.FinalizeParent(e.task, out); err != nil {
		t.Fatal(err)
	}
	if err := br.FinalizeParent(e.task, out); err != nil { // idempotent
		t.Fatalf("second finalize: %v", err)
	}
	recs, err := armdb.Export(e.store, e.scope)
	if err != nil || len(recs) != 1 {
		t.Fatalf("export: %v %v", recs, err)
	}
	r := recs[0]
	if r.Task != e.task || r.QID != "q-opaque-1" || r.Outcome != arm.OutcomeFinal || !bytes.Equal(r.Envelope, out.Final.Answer) ||
		r.EnvelopeSHA != string(ident.HashBytes(out.Final.Answer)) || r.TranscriptSHA != out.TranscriptSHA256 || r.SourceChildTask == "" || r.SourceAttempt == "" {
		t.Errorf("record %+v", r)
	}
	// The envelope is the transformation, not the child's decision payload.
	last := e.attempts()[len(e.attempts())-1]
	if bytes.Equal(r.Envelope, []byte(last.OutputJSON)) || !bytes.Contains(r.Envelope, []byte(last.OutputJSON)) {
		t.Errorf("export returned the child output instead of the final envelope: %s", r.Envelope)
	}
	// Separate storage: exactly one arm_final row with its own bytes, SHA and provenance;
	// no parent attempt or task in rundb.
	if e.count(`SELECT COUNT(*) FROM arm_final`) != 1 {
		t.Fatal("want exactly one arm_final row")
	}
	var env []byte
	var sha, srcTask, srcAttempt string
	if err := e.store.aux.QueryRow(`SELECT envelope, envelope_sha, source_child_task, source_attempt FROM arm_final`).Scan(&env, &sha, &srcTask, &srcAttempt); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env, out.Final.Answer) || sha != string(ident.HashBytes(out.Final.Answer)) || srcTask != r.SourceChildTask || srcAttempt != last.ID {
		t.Errorf("arm_final row: %s %s %s %s", env, sha, srcTask, srcAttempt)
	}
	for _, tk := range mustTasks(t, e) {
		if tk.Kind != armdb.ChildKind {
			t.Errorf("parent task in rundb: %+v", tk)
		}
	}
	for _, a := range e.attempts() {
		if a.TaskID == "" || a.TaskID == e.task.CaseID {
			t.Errorf("attempt without a child task: %+v", a)
		}
	}
	// Conflicting repeats.
	conflict := out
	f := *out.Final
	f.Answer = []byte(`{"op":"final","answer":"other","cited":[]}`)
	conflict.Final = &f
	if err := br.FinalizeParent(e.task, conflict); !errors.Is(err, arm.ErrDrift) {
		t.Errorf("conflicting envelope: %v, want drift", err)
	}
	other := out
	other.TranscriptSHA256 = "x"
	if err := br.FinalizeParent(e.task, other); !errors.Is(err, arm.ErrDrift) {
		t.Errorf("conflicting transcript: %v, want drift", err)
	}
	if recs, _ := armdb.Export(e.store, e.scope); len(recs) != 1 || !bytes.Equal(recs[0].Envelope, out.Final.Answer) {
		t.Error("a conflicting finalize changed the export")
	}
}

func mustTasks(t *testing.T, e *env) []rundb.TaskRow {
	t.Helper()
	ts, err := e.store.Tasks(e.scope)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// W07: the parent creates no ledger/call row; overflow and oversize are refused before
// admission; denied and unknown outcomes stay in the denominator with the reserve held.
func TestW07_ParentHasNoLedgerRowAndRefusalsBeforeAdmission(t *testing.T) {
	t.Run("no parent ledger or call row", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		out := e.mustRun(br)
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
		tasks, _ := e.store.Tasks(e.scope)
		for _, tk := range tasks {
			if tk.Kind != armdb.ChildKind {
				t.Errorf("non-child rundb task %s (%s): parents live only in arm_parent", tk.TaskID, tk.Kind)
			}
		}
		calls, _ := e.store.Calls(e.scope)
		if calls != e.backend.Calls() || e.count(`SELECT COUNT(*) FROM ledger`) != 2*len(e.attempts()) {
			t.Errorf("calls=%d backend=%d ledger=%d attempts=%d", calls, e.backend.Calls(), e.count(`SELECT COUNT(*) FROM ledger`), len(e.attempts()))
		}
	})
	t.Run("input oversize refused before admission", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), maxInput: 5})
		out, err := e.run(e.open())
		if err != nil || out.Code != arm.OutcomeProtocolError { // needs the executor to map ErrInputTooLarge
			t.Errorf("code=%s err=%v", out.Code, err)
		}
		if e.backend.Calls() != 0 || len(e.attempts()) != 0 || len(e.children()) != 0 || e.count(`SELECT COUNT(*) FROM ledger`) != 0 {
			t.Error("oversize input registered, reserved or called")
		}
		if n := len(e.rsv.snapshot()); n != 0 {
			t.Errorf("ReserveBound consulted %d times for an oversize input (must be refused first)", n)
		}
	})
	t.Run("stage cap refusal before admission", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), stageCap: 1})
		out := e.mustRun(e.open())
		if out.Code != arm.OutcomeBudgetBlocked || e.backend.Calls() != 0 || len(e.attempts()) != 0 {
			t.Errorf("code=%s calls=%d attempts=%d", out.Code, e.backend.Calls(), len(e.attempts()))
		}
	})
	t.Run("calls cap mid-loop keeps earlier steps", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), callsCap: 1})
		br := e.open()
		out := e.mustRun(br)
		if out.Code != arm.OutcomeBudgetBlocked || out.Decisions != 1 || out.ToolCalls != 1 || e.backend.Calls() != 1 {
			t.Errorf("outcome %+v calls=%d", out, e.backend.Calls())
		}
		if e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Error("earlier tool observation was not kept")
		}
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
		recs, _ := armdb.Export(e.store, e.scope)
		if len(recs) != 1 || recs[0].Outcome != arm.OutcomeBudgetBlocked || len(recs[0].Envelope) != 0 {
			t.Errorf("denied parent must stay in the denominator: %+v", recs)
		}
	})
	t.Run("unknown child keeps the reserve and blocks dependents", func(t *testing.T) {
		e := newEnv(t, opts{script: []runner.Completion{unknownC(), toolC("search", `{}`)}})
		br := e.open()
		out := e.mustRun(br)
		ex, _ := e.store.Exposure(e.scope)
		if out.Code != arm.OutcomeUnknown || ex.UnknownReservePico == 0 || ex.UnknownReservePico != e.unknownReserve() || e.backend.Calls() != 1 || len(e.tools.Dispatched) != 0 {
			t.Errorf("code=%s unknownReserve=%d calls=%d tools=%d", out.Code, ex.UnknownReservePico, e.backend.Calls(), len(e.tools.Dispatched))
		}
		snap := e.snapshot()
		if again := e.mustRun(e.restart()); again.Code != arm.OutcomeUnknown || e.snapshot() != snap {
			t.Error("rerun of an unknown parent changed storage")
		}
	})
}

// W08: crash, takeover and a stale claim: the old owner can no longer write anything.
func TestW08_TakeoverAndStaleClaim(t *testing.T) {
	e := newEnv(t, opts{script: baseScript(), crashPoint: "bridge.after_admit"})
	brA := e.open()
	tokA := e.tok
	if _, err := e.run(brA); !isCrash(err) {
		t.Fatalf("want crash, got %v", err)
	}
	as := e.attempts()
	if len(as) != 1 || as[0].Status != string(rundb.StateRunning) {
		t.Fatalf("attempts %+v", as)
	}
	staleAttempt := as[0]
	e.clk.Advance(time.Minute) // A's lease expires without release
	tokB, err := e.store.acquire(e.scope, 10*time.Second, e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	brB, err := e.bridgeFor(tokB)
	if err != nil {
		t.Fatal(err)
	}
	e.tok, e.br = tokB, brB
	out := e.mustRun(brB)
	if out.Code != arm.OutcomeUnknown {
		t.Fatalf("B outcome %s", out.Code)
	}
	snap := e.snapshot()

	// The old owner (stale token) tries every write path.
	stale := armdb.WriterFence{Scope: e.scope, Owner: tokA}
	now := e.clk.Now()
	if _, err := e.store.FinishFenced(stale, rundb.FinishIn{AttemptID: staleAttempt.ID, ClaimSeq: staleAttempt.ClaimSeq,
		Status: string(rundb.StateAccepted), OutputJSON: "{}", OutputSHA: ident.HashBytes([]byte("{}")), Now: now}); !errors.Is(err, armdb.ErrLeaseLost) {
		t.Errorf("FinishFenced by old owner: %v", err)
	}
	if _, err := e.store.AdmitFenced(stale, rundb.AdmitIn{TaskID: staleAttempt.TaskID, RunnerFP: "fp", ReservePico: 1000, Now: now}, 2); !errors.Is(err, armdb.ErrLeaseLost) {
		t.Errorf("AdmitFenced by old owner: %v", err)
	}
	if _, err := e.store.RecoverRunningFenced(stale, now); !errors.Is(err, armdb.ErrLeaseLost) {
		t.Errorf("RecoverRunningFenced by old owner: %v", err)
	}
	if err := brA.FinalizeParent(e.task, out); !errors.Is(err, armdb.ErrLeaseLost) {
		t.Errorf("FinalizeParent by old bridge: %v", err)
	}
	if err := brA.Seal([]armdb.ParentSpec{{Task: e.task, QID: "q-opaque-1"}}); !errors.Is(err, armdb.ErrLeaseLost) {
		t.Errorf("Seal by old bridge: %v", err)
	}
	if e.snapshot() != snap {
		t.Error("the old owner changed storage after takeover")
	}

	// Stale claim under a VALID fence: a late finish of a recovered (unknown) attempt is
	// evidence only; it neither selects nor releases the reserve.
	fenceB := armdb.WriterFence{Scope: e.scope, Owner: tokB}
	exBefore, _ := e.store.Exposure(e.scope)
	if _, err := e.store.FinishFenced(fenceB, rundb.FinishIn{AttemptID: staleAttempt.ID, ClaimSeq: staleAttempt.ClaimSeq,
		Status: string(rundb.StateAccepted), OutputJSON: "{}", OutputSHA: ident.HashBytes([]byte("{}")), Now: now}); err != nil {
		t.Fatal(err)
	}
	exAfter, _ := e.store.Exposure(e.scope)
	got := e.attempts()[0]
	if exAfter != exBefore || got.Status != string(rundb.StateUnknown) {
		t.Errorf("stale claim changed state: %+v exposure %v -> %v", got, exBefore, exAfter)
	}
	if tasks := e.children(); len(tasks) != 1 || tasks[0].SelectedAttemptID != "" {
		t.Errorf("stale claim selected an attempt: %+v", tasks)
	}
}

// W09: dependency direction. arm core must not know rundb/attempt/armdb; rundb and
// attempt must not import arm; armdb stays under G3.
func TestW09_DependencyDirection(t *testing.T) {
	imports := func(dir string) map[string][]string {
		out := map[string][]string{}
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				out[path] = append(out[path], p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const base = "aluna/minerva/experiments/"
	for path, imps := range imports("..") { // arm core, armtest and armdb
		isCore := filepath.Dir(path) == ".."
		for _, p := range imps {
			if strings.HasPrefix(p, base+"g3/") {
				t.Errorf("%s imports G3: %s", path, p)
			}
			if isCore && (strings.HasPrefix(p, base+"evalkit/rundb") || strings.HasPrefix(p, base+"evalkit/attempt") || strings.HasPrefix(p, base+"evalkit/arm/armdb")) {
				t.Errorf("arm core %s imports %s", path, p)
			}
		}
	}
	for _, pkg := range []string{"../../rundb", "../../attempt", "../../ident"} {
		for path, imps := range imports(pkg) {
			for _, p := range imps {
				if strings.HasPrefix(p, base+"evalkit/arm") {
					t.Errorf("%s imports arm: %s", path, p)
				}
			}
		}
	}
	if len(imports(".")) == 0 {
		t.Error("armdb has no production files")
	}
}

// ReserveBound is the honest seam: the bound is computed from the profile, the actual
// input size and max output; it grows with the request and is never consulted for an
// input the spec pin refuses.
func TestW07_ReserveBoundGrowsWithInput(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	out := e.mustRun(e.open())
	if out.Code != arm.OutcomeFinal {
		t.Fatal(out.Code)
	}
	calls := e.rsv.snapshot()
	as := e.attempts()
	if len(calls) != 2 || len(as) != 2 {
		t.Fatalf("reserve calls=%d attempts=%d", len(calls), len(as))
	}
	if calls[1].input <= calls[0].input || calls[1].pico <= calls[0].pico {
		t.Errorf("bound must grow with the history: %+v", calls)
	}
	for i, c := range calls {
		if c.profile != "profile-1" || c.maxOut != 64 || as[i].ReservePico != c.pico {
			t.Errorf("call %d: %+v attempt reserve %d", i, c, as[i].ReservePico)
		}
	}
}

// The input-size pin is part of the spec: changing it across a resume is drift, and an
// oversize input never reaches ReserveBound.
func TestW07_InputPinIsImmutableAcrossResume(t *testing.T) {
	e := newEnv(t, opts{script: baseScript(), crashPoint: "bridge.after_admit"})
	if _, err := e.run(e.open()); !isCrash(err) {
		t.Fatal(err)
	}
	br := e.restart()
	before := e.snapshot()
	s := e.spec
	s.Limits.MaxModelInputBytes = 1 << 30
	out, err := e.runArm(br, schemaArm{&armtest.ScriptedAgent{ArmSpec: s}}) // same digest string: pin drift must still be caught
	if err != nil || out.Code != arm.OutcomeDrift || e.snapshot() != before || e.backend.Calls() != 0 {
		t.Errorf("code=%s err=%v", out.Code, err)
	}
}

// Fault INSIDE the WriterTx callback after part of the writes: everything rolls back.
func TestW03_FaultInsideArmCommitRollsBackFully(t *testing.T) {
	t.Run("tool commit: observation written, handles fail", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		e.exec1(`CREATE TRIGGER fault_handle BEFORE INSERT ON arm_handle BEGIN SELECT RAISE(ABORT, 'injected fault'); END`)
		before := e.snapshot()
		_, err := e.run(br)
		if err == nil || !strings.Contains(err.Error(), "injected fault") {
			t.Fatalf("want the injected fault, got %v", err)
		}
		if e.count(`SELECT COUNT(*) FROM arm_obs`) != 0 || e.count(`SELECT COUNT(*) FROM arm_handle`) != 0 {
			t.Error("partial tool commit survived")
		}
		_ = before
		e.exec1(`DROP TRIGGER fault_handle`)
		out := e.mustRun(e.restart())
		if out.Code != arm.OutcomeFinal || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Errorf("recovery: code=%s obs=%d", out.Code, e.count(`SELECT COUNT(*) FROM arm_obs`))
		}
		e.oneEffectPerAttempt()
	})
	t.Run("finalize: final row fails, parent terminal not written", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		out := e.mustRun(br)
		e.exec1(`CREATE TRIGGER fault_final BEFORE INSERT ON arm_final BEGIN SELECT RAISE(ABORT, 'injected fault'); END`)
		before := e.snapshot()
		if err := br.FinalizeParent(e.task, out); err == nil || !strings.Contains(err.Error(), "injected fault") {
			t.Fatalf("want the injected fault, got %v", err)
		}
		if e.snapshot() != before {
			t.Error("a failed finalize left a partial write (parent terminal or provenance)")
		}
		e.exec1(`DROP TRIGGER fault_final`)
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
	})
}

// Fake fidelity: the pieces of the future seam the fake must already behave like.
func TestFake_SeamFidelity(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	tok, _ := e.store.acquire(e.scope, time.Minute, e.clk.Now())
	f := armdb.WriterFence{Scope: e.scope, Owner: tok}
	task := rundb.TaskSpec{TaskID: "t1", Kind: armdb.ChildKind, Scope: e.scope, QID: "q", RequestSHA: ident.HashBytes([]byte("r")), State: rundb.StateUnrun}
	if err := e.store.AddTasksFenced(f, e.clk.Now(), []rundb.TaskSpec{task}); err != nil {
		t.Fatal(err)
	}
	in := rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", ReservePico: 10, Now: e.clk.Now()}
	if _, err := e.store.AdmitFenced(f, in, 2); ident.CodeOf(err) != ident.CodeIdentityDrift { // wrong ordinal
		t.Errorf("expectedN mismatch: %v", err)
	}
	if e.count(`SELECT COUNT(*) FROM attempt`) != 0 || e.count(`SELECT COUNT(*) FROM ledger`) != 0 {
		t.Error("expectedN mismatch wrote an attempt or reserve")
	}
	if _, err := e.store.AdmitFenced(f, in, 1); err != nil {
		t.Fatal(err)
	}
	// A second scope: tasks and recovery are isolated by fence scope.
	other := "arm-answer-other"
	if _, err := e.store.db.EnsureRun(rundb.RunSpec{Scope: other, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		AllocationID: "alloc-2", StageCapPico: 1_000_000, CallsCap: 10, Billing: rundb.BillingMetered, MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	tokO, _ := e.store.acquire(other, time.Minute, e.clk.Now())
	fo := armdb.WriterFence{Scope: other, Owner: tokO}
	if err := e.store.AddTasksFenced(fo, e.clk.Now(), []rundb.TaskSpec{task}); err == nil {
		t.Error("task of another scope accepted under a foreign fence")
	}
	if _, err := e.store.AdmitFenced(fo, rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", Now: e.clk.Now()}, 2); err == nil {
		t.Error("admit of a task outside the fence scope")
	}
	if n, err := e.store.RecoverRunningFenced(fo, e.clk.Now()); err != nil || n != 0 {
		t.Errorf("recovery crossed scopes: n=%d err=%v", n, err)
	}
	as, _ := e.store.Attempts("t1")
	if len(as) != 1 || as[0].Status != string(rundb.StateRunning) {
		t.Errorf("foreign recovery touched the attempt: %+v", as)
	}
	if n, err := e.store.RecoverRunningFenced(f, e.clk.Now()); err != nil || n != 1 {
		t.Errorf("own-scope recovery: n=%d err=%v", n, err)
	}
}
