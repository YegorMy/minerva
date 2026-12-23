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

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armtest"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/runner"
)

// baseScript: model(step 0) -> tool search (step 1) -> model(step 2) -> final citing h1.
func baseScript() []runner.Completion {
	return []runner.Completion{toolC("search", `{}`), finalC("h1")}
}

// W01: opening a G3 run.db creates no arm tables; the arm path creates them only through
// Init and leaves every legacy table untouched.
func TestW01_G3OpenCreatesNoArmTables(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	ro, err := rundb.OpenReadOnly(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	ro.Close()
	for n := range tableNames(t, e.db) {
		if strings.HasPrefix(n, "arm_") {
			t.Fatalf("G3 open/read created %s", n)
		}
	}
	e.open()
	names := tableNames(t, e.db)
	for _, n := range []string{"arm_parent", "arm_obs", "arm_handle", "arm_final"} {
		if !names[n] {
			t.Errorf("Init did not create %s", n)
		}
	}
	if err := e.br.Init(); err != nil {
		t.Errorf("second Init: %v", err)
	}
	if err := e.br.Seal([]armdb.ParentSpec{{Task: e.task, QID: "q-opaque-1"}}); err != nil || e.count(`SELECT COUNT(*) FROM arm_parent`) != 1 {
		t.Errorf("Seal must create exactly the scheduled parents, idempotently: %v", err)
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

// W02: the identity pin precedes every paid effect: after a crash, a changed digest,
// profile, input or request is drift, with no payment and no storage change.
func TestW02_IdentityPinBeforePayment(t *testing.T) {
	e := newEnv(t, opts{script: baseScript(), crashPoint: "bridge.after_admit"})
	if _, err := e.run(e.open()); !isCrash(err) {
		t.Fatalf("want crash after admit, got %v", err)
	}
	before := e.snapshot()
	br := e.open()
	good := schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}
	in := e.input()
	in.Question = "other?"
	cases := map[string]func() (arm.Outcome, error){
		"changed spec digest": func() (arm.Outcome, error) {
			return e.exec(br, "digest-2", "profile-1").Run(ctx, good, e.task, e.input())
		},
		"changed profile": func() (arm.Outcome, error) {
			return e.exec(br, specDigest(e.spec), "profile-2").Run(ctx, good, e.task, e.input())
		},
		"changed input": func() (arm.Outcome, error) {
			return e.exec(br, specDigest(e.spec), "profile-1").Run(ctx, good, e.task, in)
		},
		"changed request": func() (arm.Outcome, error) {
			return e.exec(br, specDigest(e.spec), "profile-1").Run(ctx, &instructionDrift{good}, e.task, e.input())
		},
	}
	for name, run := range cases {
		if out, err := run(); err != nil || out.Code != arm.OutcomeDrift {
			t.Errorf("%s: code=%s err=%v (want drift)", name, out.Code, err)
		}
	}
	if e.backend.Calls() != 0 || e.snapshot() != before {
		t.Error("a rejected resume paid or changed storage")
	}
}

// W03: at most one payment and one settlement per attempt at every crash point; a
// running attempt is never resent (it becomes unknown with its reserve held).
func TestW03_CrashPointsOneEffectPerAttempt(t *testing.T) {
	cases := []struct {
		point           string
		want            arm.TerminalOutcome
		calls, attempts int
	}{
		{"bridge.after_admit", arm.OutcomeUnknown, 0, 1},       // admitted, never called
		{"bridge.before_finish", arm.OutcomeUnknown, 1, 1},     // called, never finished
		{"bridge.after_finish", arm.OutcomeFinal, 2, 2},        // finished: replayed from storage
		{"journal.commit_model_after", arm.OutcomeFinal, 2, 2}, // committed
		{"tools.after_dispatch", arm.OutcomeFinal, 2, 2},       // tool re-run, model not re-called
	}
	for _, c := range cases {
		t.Run(c.point, func(t *testing.T) {
			e := newEnv(t, opts{script: baseScript(), crashPoint: c.point})
			if _, err := e.run(e.open()); !isCrash(err) {
				t.Fatalf("want crash, got %v", err)
			}
			out := e.mustRun(e.open())
			if out.Code != c.want || e.backend.Calls() != c.calls || len(e.attempts()) != c.attempts {
				t.Errorf("code=%s calls=%d attempts=%d; want %s/%d/%d", out.Code, e.backend.Calls(), len(e.attempts()), c.want, c.calls, c.attempts)
			}
			e.oneEffectPerAttempt()
			if c.want == arm.OutcomeUnknown {
				if ex, _ := e.db.Exposure(e.scope); e.unknownReserve() == 0 || ex.UnknownReservePico != e.unknownReserve() {
					t.Errorf("unknown reserve not held: %+v", ex)
				}
			}
			snap := e.snapshot()
			if again := e.mustRun(e.open()); again.Code != out.Code || e.snapshot() != snap {
				t.Error("a further restart changed storage")
			}
		})
	}
}

// Transport failures retry up to the cap and the retry counter survives a restart;
// other failures are not retried.
func TestW03_Retries(t *testing.T) {
	cases := []struct {
		name            string
		o               opts
		want            arm.TerminalOutcome
		calls, attempts int
	}{
		{"transport twice then ok", opts{maxTech: 2, script: []runner.Completion{transportFail(), transportFail(), toolC("search", `{}`), finalC("h1")}}, arm.OutcomeFinal, 4, 4},
		{"retries exhausted", opts{maxTech: 1, script: []runner.Completion{transportFail(), transportFail(), toolC("search", `{}`)}}, arm.OutcomeFailed, 2, 2},
		{"protocol error is not retried", opts{maxTech: 3, script: []runner.Completion{malformedC(), toolC("search", `{}`)}}, arm.OutcomeProtocolError, 1, 1},
		{"restart after a failed attempt keeps the count", opts{maxTech: 0, script: []runner.Completion{transportFail(), toolC("search", `{}`)}, crashPoint: "bridge.after_finish"}, arm.OutcomeFailed, 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, c.o)
			out, err := e.run(e.open())
			if c.o.crashPoint != "" {
				if !isCrash(err) {
					t.Fatalf("want crash, got %v", err)
				}
				out, err = e.run(e.open())
			}
			if err != nil || out.Code != c.want || e.backend.Calls() != c.calls || len(e.attempts()) != c.attempts {
				t.Errorf("code=%s err=%v calls=%d attempts=%d; want %s/%d/%d", out.Code, err, e.backend.Calls(), len(e.attempts()), c.want, c.calls, c.attempts)
			}
			e.oneEffectPerAttempt()
		})
	}
}

// W04: a tool result committed before a crash is reused; one not committed is
// dispatched again, once, and committed once.
func TestW04_ToolResultSurvivesRestart(t *testing.T) {
	e := newEnv(t, opts{script: baseScript(), crashPoint: "journal.commit_tool_after"})
	if _, err := e.run(e.open()); !isCrash(err) {
		t.Fatalf("want crash, got %v", err)
	}
	if out := e.mustRun(e.open()); out.Code != arm.OutcomeFinal || len(e.tools.Dispatched) != 1 || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
		t.Errorf("committed tool result was not reused: dispatched=%d", len(e.tools.Dispatched))
	}
	e = newEnv(t, opts{script: baseScript(), crashPoint: "tools.after_dispatch"})
	if _, err := e.run(e.open()); !isCrash(err) {
		t.Fatalf("want crash, got %v", err)
	}
	if out := e.mustRun(e.open()); out.Code != arm.OutcomeFinal || len(e.tools.Dispatched) != 2 || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
		t.Errorf("uncommitted tool result: dispatched=%d", len(e.tools.Dispatched))
	}
}

// transformArm makes the Final envelope a TRANSFORMATION of the last decision payload.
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

// W06: the final output of a parent is its own arm_final row (no parent task or attempt
// in rundb); export returns finalized parents only; finalize is idempotent and a
// conflicting finalize is drift.
func TestW06_FinalParentSeparateAndExport(t *testing.T) {
	e := newEnv(t, opts{script: baseScript()})
	br := e.open()
	out, err := e.runArm(br, transformArm{schemaArm{&armtest.ScriptedAgent{ArmSpec: e.spec}}})
	if err != nil || out.Code != arm.OutcomeFinal {
		t.Fatalf("%v %v", out.Code, err)
	}
	if recs, err := armdb.Export(e.db, e.scope); err != nil || len(recs) != 0 {
		t.Fatalf("export before finalize: %v %v", recs, err)
	}
	if err := br.FinalizeParent(e.task, out); err != nil {
		t.Fatal(err)
	}
	if err := br.FinalizeParent(e.task, out); err != nil {
		t.Fatalf("second finalize: %v", err)
	}
	recs, err := armdb.Export(e.db, e.scope)
	if err != nil || len(recs) != 1 {
		t.Fatalf("export: %v %v", recs, err)
	}
	last := e.byCall(1) // the call that produced the final decision
	r := recs[0]
	if r.Task != e.task || r.QID != "q-opaque-1" || r.Outcome != arm.OutcomeFinal || !bytes.Equal(r.Envelope, out.Final.Answer) ||
		r.EnvelopeSHA != string(ident.HashBytes(out.Final.Answer)) || r.SourceChildTask != last.TaskID || r.SourceAttempt != last.ID {
		t.Errorf("record %+v (last attempt %s of %s)", r, last.ID, last.TaskID)
	}
	if bytes.Equal(r.Envelope, []byte(last.OutputJSON)) || !bytes.Contains(r.Envelope, []byte(last.OutputJSON)) {
		t.Errorf("export returned the child output instead of the final envelope: %s", r.Envelope)
	}
	if e.count(`SELECT COUNT(*) FROM arm_final`) != 1 {
		t.Error("want exactly one arm_final row")
	}
	tasks, _ := e.db.Tasks(e.scope)
	for _, tk := range tasks {
		if tk.Kind != armdb.ChildKind {
			t.Errorf("parent task in rundb: %+v", tk)
		}
	}
	other := out
	f := *out.Final
	f.Answer = []byte(`{"op":"final","answer":"other","cited":[]}`)
	other.Final = &f
	if err := br.FinalizeParent(e.task, other); !errors.Is(err, arm.ErrDrift) {
		t.Errorf("conflicting finalize: %v, want drift", err)
	}
}

// W07: a parent costs nothing; the reserve bound grows with the input; oversize input,
// stage cap and calls cap refuse before payment; an unknown child keeps its reserve.
func TestW07_ReserveAndRefusals(t *testing.T) {
	t.Run("parent has no ledger row; reserve grows with the history", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		out := e.mustRun(br)
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
		calls := e.rsv.snapshot()
		if len(calls) != 2 || calls[1].pico <= calls[0].pico {
			t.Fatalf("reserve bound must grow: %+v", calls)
		}
		for i, c := range calls {
			if a := e.byCall(i); c.profile != "profile-1" || c.maxOut != 64 || a.ReservePico != c.pico {
				t.Errorf("call %d: %+v attempt %s reserve %d", i, c, a.ID, a.ReservePico)
			}
		}
		if n, _ := e.db.Calls(e.scope); n != e.backend.Calls() || e.count(`SELECT COUNT(*) FROM ledger`) != 2*len(e.attempts()) {
			t.Errorf("calls=%d backend=%d: only child attempts may reach the ledger", n, e.backend.Calls())
		}
	})
	t.Run("settled spend is the priced cost, not the reserve", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		e.mustRun(e.open())
		want, _ := e.price.Cost(e.backend.Profile(), usage())
		ex, _ := e.db.Exposure(e.scope)
		if want != 10 || ex.SettledPico != 2*want || ex.OpenReservePico != 0 {
			t.Errorf("settled %d (open reserve %d), want %d for two attempts", ex.SettledPico, ex.OpenReservePico, 2*want)
		}
	})
	t.Run("oversize input refused before admission", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), maxInput: 5})
		out, err := e.run(e.open())
		if err != nil || out.Code != arm.OutcomeProtocolError || e.backend.Calls() != 0 || len(e.children()) != 0 ||
			e.count(`SELECT COUNT(*) FROM ledger`) != 0 || len(e.rsv.snapshot()) != 0 {
			t.Errorf("code=%s err=%v children=%d reserve calls=%d", out.Code, err, len(e.children()), len(e.rsv.snapshot()))
		}
	})
	t.Run("input limit change across a resume is drift", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), crashPoint: "bridge.after_admit"})
		if _, err := e.run(e.open()); !isCrash(err) {
			t.Fatal(err)
		}
		before := e.snapshot()
		s := e.spec
		s.Limits.MaxModelInputBytes = 1 << 30
		out, err := e.runArm(e.open(), schemaArm{&armtest.ScriptedAgent{ArmSpec: s}}) // digest follows the spec
		if err != nil || out.Code != arm.OutcomeDrift || e.snapshot() != before {
			t.Errorf("code=%s err=%v", out.Code, err)
		}
	})
	t.Run("stage cap refusal before admission", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), stageCap: 1})
		if out := e.mustRun(e.open()); out.Code != arm.OutcomeBudgetBlocked || e.backend.Calls() != 0 || len(e.attempts()) != 0 {
			t.Errorf("code=%s calls=%d", out.Code, e.backend.Calls())
		}
	})
	t.Run("calls cap mid-loop keeps earlier steps and the denominator", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript(), callsCap: 1})
		br := e.open()
		out := e.mustRun(br)
		if out.Code != arm.OutcomeBudgetBlocked || out.Decisions != 1 || out.ToolCalls != 1 || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Errorf("outcome %+v", out)
		}
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
		if recs, _ := armdb.Export(e.db, e.scope); len(recs) != 1 || recs[0].Outcome != arm.OutcomeBudgetBlocked || len(recs[0].Envelope) != 0 {
			t.Errorf("a blocked parent must stay in the denominator: %+v", recs)
		}
	})
	t.Run("unknown child keeps the reserve and blocks dependents", func(t *testing.T) {
		e := newEnv(t, opts{script: []runner.Completion{unknownC(), toolC("search", `{}`)}})
		out := e.mustRun(e.open())
		ex, _ := e.db.Exposure(e.scope)
		if out.Code != arm.OutcomeUnknown || ex.UnknownReservePico == 0 || ex.UnknownReservePico != e.unknownReserve() || len(e.tools.Dispatched) != 0 {
			t.Errorf("code=%s unknownReserve=%d tools=%d", out.Code, ex.UnknownReservePico, len(e.tools.Dispatched))
		}
		snap := e.snapshot()
		if again := e.mustRun(e.open()); again.Code != arm.OutcomeUnknown || e.snapshot() != snap {
			t.Error("rerun of an unknown parent changed storage")
		}
	})
}

// A write that fails halfway rolls back completely (a trigger aborts the second insert).
func TestArmWritesAreAtomic(t *testing.T) {
	t.Run("tool commit: observation written, handles fail", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		e.exec1(`CREATE TRIGGER fault_handle BEFORE INSERT ON arm_handle BEGIN SELECT RAISE(ABORT, 'injected fault'); END`)
		if _, err := e.run(br); err == nil || !strings.Contains(err.Error(), "injected fault") {
			t.Fatalf("want the injected fault, got %v", err)
		}
		if e.count(`SELECT COUNT(*) FROM arm_obs`) != 0 || e.count(`SELECT COUNT(*) FROM arm_handle`) != 0 {
			t.Error("partial tool commit survived")
		}
		e.exec1(`DROP TRIGGER fault_handle`)
		if out := e.mustRun(e.open()); out.Code != arm.OutcomeFinal || e.count(`SELECT COUNT(*) FROM arm_obs`) != 1 {
			t.Errorf("recovery: %s", out.Code)
		}
	})
	t.Run("finalize: final row fails, nothing else changes", func(t *testing.T) {
		e := newEnv(t, opts{script: baseScript()})
		br := e.open()
		out := e.mustRun(br)
		e.exec1(`CREATE TRIGGER fault_final BEFORE INSERT ON arm_final BEGIN SELECT RAISE(ABORT, 'injected fault'); END`)
		before := e.snapshot()
		if err := br.FinalizeParent(e.task, out); err == nil || !strings.Contains(err.Error(), "injected fault") || e.snapshot() != before {
			t.Fatalf("failed finalize must leave no partial write: %v", err)
		}
		e.exec1(`DROP TRIGGER fault_final`)
		if err := br.FinalizeParent(e.task, out); err != nil {
			t.Fatal(err)
		}
	})
}

// W09: dependency direction. arm core must not know rundb/attempt/armdb; rundb and
// attempt must not import arm; nothing under arm imports G3.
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
	const base = "github.com/YegorMy/minerva/experiments/"
	for path, imps := range imports("..") {
		core := filepath.Dir(path) == ".."
		for _, p := range imps {
			if strings.HasPrefix(p, base+"g3/") {
				t.Errorf("%s imports G3: %s", path, p)
			}
			if core && (strings.HasPrefix(p, base+"evalkit/rundb") || strings.HasPrefix(p, base+"evalkit/attempt") || strings.HasPrefix(p, base+"evalkit/arm/armdb")) {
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
}
