package judge_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// start registers the plan of a fresh world in a fresh run directory.
func start(t *testing.T, w *world, b runner.Backend, o judge.RunOptions) (string, judge.JudgePlan, []judge.BlindPacket) {
	t.Helper()
	plan, ps := w.build(t)
	dir := t.TempDir()
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return dir, plan, ps
}

func run(t *testing.T, dir string, b runner.Backend, plan judge.JudgePlan, ps []judge.BlindPacket, w *world, o judge.RunOptions) judge.RunReport {
	t.Helper()
	rep, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func TestG11FirstParsedVerdictIsFinalAndReplaysWithoutTheRunner(t *testing.T) {
	w := newWorld(t, 2)
	b := newFakeJudge()
	b.respond = func(blind string, n int) runner.Completion {
		if n == 1 && strings.HasSuffix(blind, "0") {
			return raw(string(verdictJSON("no")))
		}
		return raw(string(verdictJSON("yes"))) // a later call would flip some answers: it must never happen
	}
	o := opts(t)
	dir, plan, ps := start(t, w, b, o)
	rep := run(t, dir, b, plan, ps, w, o)
	if b.callCount() != 10 || rep.Total != 10 || rep.Yes+rep.No != 10 {
		t.Fatalf("calls=%d report=%+v", b.callCount(), rep)
	}
	first, err := judge.Outcomes(dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	run(t, dir, b, plan, ps, w, o) // resume: nothing is sent again
	again, _ := judge.Outcomes(dir, plan)
	if b.callCount() != 10 {
		t.Fatalf("resume called the judge: %d calls", b.callCount())
	}
	for i := range first {
		if first[i].State != again[i].State || first[i].JudgeID != plan.Judge.ID() || first[i].AnswerSHA == "" || len(first[i].Attempts) != 1 {
			t.Fatalf("outcome %d changed or unbound: %+v / %+v", i, first[i], again[i])
		}
	}
}

func TestG11ExplanationDefectsNeverTriggerANewCall(t *testing.T) {
	w := newWorld(t, 1)
	cases := map[string]struct{ out, state, defect string }{
		"missing":    {`{"verdict":"yes"}`, "yes", "missing"},
		"null":       {`{"explanation":null,"verdict":"No"}`, "no", "not_string"},
		"number":     {`{"explanation":7,"verdict":"yes"}`, "yes", "not_string"},
		"too long":   {`{"explanation":"` + strings.Repeat("я", 2500) + `","verdict":"yes"}`, "yes", "too_long"},
		"upper case": {`{"explanation":"x","verdict":" YES "}`, "yes", ""},
	}
	for name, c := range cases {
		b := newFakeJudge()
		b.respond = func(string, int) runner.Completion { return raw(c.out) }
		o := opts(t)
		dir, plan, ps := start(t, w, b, o)
		run(t, dir, b, plan, ps, w, o)
		if b.callCount() != 5 {
			t.Fatalf("%s: %d calls for 5 tasks (an explanation defect spent a new call)", name, b.callCount())
		}
		outs, _ := judge.Outcomes(dir, plan)
		for _, x := range outs {
			if string(x.State) != c.state || x.ExplanationDefect != c.defect {
				t.Fatalf("%s: %+v", name, x)
			}
		}
	}
}

func TestG11UnparsedFailedUnknownAndUnrunStayDistinct(t *testing.T) {
	w := newWorld(t, 1) // five tasks, one per cell
	plan0, _ := w.build(t)
	by := map[string]string{}
	for i, l := range plan0.Links {
		by[l.BlindID] = []string{"off", "dupkeys", "transport", "unknown", "ok"}[i]
	}
	b := newFakeJudge()
	b.respond = func(blind string, n int) runner.Completion {
		switch by[blind] {
		case "off": // a string verdict outside the protocol: unparsed, saved, never retried
			return raw(`{"explanation":"x","verdict":"maybe"}`)
		case "dupkeys": // structurally broken: retried by the whitelist, then unparsed
			return raw(`{"explanation":"x","verdict":"yes","verdict":"no"}`)
		case "transport":
			return failed(runner.CodeTransport)
		case "unknown":
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1}}
		}
		return raw(string(verdictJSON("yes")))
	}
	o := opts(t)
	dir, plan, ps := start(t, w, b, o)
	run(t, dir, b, plan, ps, w, o)
	outs, _ := judge.Outcomes(dir, plan)
	for _, x := range outs {
		kind := by[plan.Links[indexOfBlind(plan, x.TaskID)].BlindID]
		want := map[string]judge.OutcomeState{"off": judge.StateUnparsed, "dupkeys": judge.StateUnparsed, "transport": judge.StateFailed, "unknown": judge.StateUnknown, "ok": judge.StateYes}[kind]
		wantAtt := map[string]int{"off": 1, "dupkeys": 3, "transport": 3, "unknown": 1, "ok": 1}[kind]
		if x.State != want || len(x.Attempts) != wantAtt {
			t.Fatalf("%s: state %s attempts %d, want %s/%d", kind, x.State, len(x.Attempts), want, wantAtt)
		}
		if x.State == judge.StateNo {
			t.Fatalf("%s became a semantic no", kind)
		}
	}
	// the unknown outcome is not retried by a resume
	before := b.callCount()
	run(t, dir, b, plan, ps, w, o)
	if b.callCount() != before {
		t.Fatalf("resume re-sent work: %d -> %d", before, b.callCount())
	}
}

func indexOfBlind(p judge.JudgePlan, taskID string) int {
	for i, l := range p.Links {
		if l.TaskID == taskID {
			return i
		}
	}
	return -1
}

func TestG11RetryWhitelistRecoversTheSameRequest(t *testing.T) {
	w := newWorld(t, 1)
	b := newFakeJudge()
	b.respond = func(blind string, n int) runner.Completion {
		if n < 3 {
			return failed(runner.CodeHTTPStatus)
		}
		return raw(string(verdictJSON("no")))
	}
	o := opts(t)
	dir, plan, ps := start(t, w, b, o)
	run(t, dir, b, plan, ps, w, o)
	outs, _ := judge.Outcomes(dir, plan)
	if c := stateCounts(t, outs); c[judge.StateNo] != 5 || b.callCount() != 15 {
		t.Fatalf("states %v calls %d", c, b.callCount())
	}
	seen := map[string]bool{}
	for _, in := range b.inputs {
		seen[in] = true
	}
	if len(seen) != 5 {
		t.Fatalf("retries changed the request: %d distinct inputs", len(seen))
	}
}

func TestG11CrashRecoveryAndFence(t *testing.T) {
	w := newWorld(t, 1)
	b := newFakeJudge()
	o := opts(t)
	dir, plan, ps := start(t, w, b, o)
	o.Concurrency = 1
	var crashed atomic.Bool
	o.Faults.CrashAfterAdmit = func(string) bool { return !crashed.Swap(true) }
	_, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, o)
	if !errors.Is(err, judge.ErrSimulatedCrash) {
		t.Fatalf("expected the simulated crash, got %v", err)
	}
	o.Faults = judge.Faults{}
	before := b.callCount()
	rep := run(t, dir, b, plan, ps, w, o)
	if rep.Unknown != 1 || b.callCount()-before != 4 {
		t.Fatalf("an admitted call without a reply must be unknown and not re-sent: %+v calls %d", rep, b.callCount()-before)
	}
	outs, _ := judge.Outcomes(dir, plan)
	if stateCounts(t, outs)[judge.StateUnknown] != 1 {
		t.Fatalf("unknown lost: %v", stateCounts(t, outs))
	}
	// a durable reply whose confirmation was lost replays without the runner
	w2 := newWorld(t, 1)
	b2 := newFakeJudge()
	o2 := opts(t)
	o2.Concurrency = 1
	dir2, plan2, ps2 := start(t, w2, b2, o2)
	o2.Faults.CrashAfterFinish = func(string) bool { return true }
	if _, err := judge.Run(context.Background(), dir2, b2, plan2, ps2, w2.sel, o2); !errors.Is(err, judge.ErrSimulatedCrash) {
		t.Fatalf("got %v", err)
	}
	o2.Faults = judge.Faults{}
	n := b2.callCount()
	run(t, dir2, b2, plan2, ps2, w2, o2)
	if b2.callCount()-n != 4 {
		t.Fatalf("the finished task was dispatched again: %d new calls", b2.callCount()-n)
	}
}

func TestG11CallPolicyTimeoutConcurrencyAndBlindInput(t *testing.T) {
	w := newWorld(t, 2)
	b := newFakeJudge()
	b.hold = 20 * time.Millisecond
	o := opts(t)
	o.Concurrency = 8 // asking for more than the plan allows never exceeds 2
	dir, plan, ps := start(t, w, b, o)
	run(t, dir, b, plan, ps, w, o)
	if b.max > 2 || b.max < 1 {
		t.Fatalf("concurrency %d", b.max)
	}
	for _, d := range b.deadline {
		if d <= 0 || d > 300*time.Second {
			t.Fatalf("call timeout %v is not <= 300s", d)
		}
	}
	for _, in := range b.inputs {
		for _, leak := range []string{"hybrid", "terra", "raw", "c001", "citation", "attempt", labelPath} {
			if hasText(in, leak) {
				t.Fatalf("judge input leaks %q", leak)
			}
		}
	}
}

func TestG09JudgeVersionsShareOneCapAndOneAmendment(t *testing.T) {
	w := newWorld(t, 2)
	b := newFakeJudge()
	o := opts(t)
	o.CallsCap = 14 // a lower cap than 705 is allowed (tests); the production cap is the constant
	plan1, ps1 := w.build(t)
	dir := t.TempDir()
	if err := judge.Register(dir, b, plan1, ps1, w.sel, o); err != nil {
		t.Fatal(err)
	}
	if judge.CallsCap != 705 || judge.BudgetScope != "g3-cal-judge" || judge.MaxAttempts != 3 {
		t.Fatalf("constants %d %s %d", judge.CallsCap, judge.BudgetScope, judge.MaxAttempts)
	}
	run(t, dir, b, plan1, ps1, w, o)
	// a second judge version (one amendment) lives in the same run.db and shares the counter
	w.id = judge.DefaultIdentity([]byte(`{"profile":"haiku-v2"}`))
	o2 := o
	o2.ProfileBytes = []byte(`{"profile":"haiku-v2"}`)
	plan2, ps2 := w.build(t)
	if plan2.Judge.ID() == plan1.Judge.ID() {
		t.Fatal("identity did not change")
	}
	if err := judge.Register(dir, b, plan2, ps2, w.sel, o2); err != nil {
		t.Fatal(err)
	}
	before := b.callCount()
	rep := run(t, dir, b, plan2, ps2, w, o2)
	if b.callCount()-before != 4 || rep.Calls != 14 || rep.BudgetBlocked != 6 {
		t.Fatalf("second version made %d calls (total %d), budget_blocked %d: the cap must be shared", b.callCount()-before, rep.Calls, rep.BudgetBlocked)
	}
	outs, _ := judge.Outcomes(dir, plan2)
	if c := stateCounts(t, outs); c[judge.StateBudgetBlocked] != 6 || c[judge.StateYes] != 4 {
		t.Fatalf("outcomes %v", c)
	}
	// a third identity is a second amendment: refused
	w.id = judge.DefaultIdentity([]byte(`{"profile":"haiku-v3"}`))
	o3 := o
	o3.ProfileBytes = []byte(`{"profile":"haiku-v3"}`)
	plan3, ps3 := w.build(t)
	if err := judge.Register(dir, b, plan3, ps3, w.sel, o3); err == nil {
		t.Fatal("a third judge version was registered")
	}
	// the same run directory with the default options has the 705 cap
	dir4 := t.TempDir()
	w4 := newWorld(t, 1)
	p4, k4 := w4.build(t)
	if err := judge.Register(dir4, b, p4, k4, w4.sel, opts(t)); err != nil {
		t.Fatal(err)
	}
	if n, err := judge.ScopeCallsCap(dir4); err != nil || n != 705 {
		t.Fatalf("scope cap %d %v", n, err)
	}
}

func TestG10StaleAnswerForeignTaskAndPacketsAreRefusedBeforeAnyCall(t *testing.T) {
	w := newWorld(t, 1)
	b := newFakeJudge()
	o := opts(t)
	plan, ps := w.build(t)
	dir := t.TempDir()
	stale := map[string]answer.SelectedAnswer{}
	for k, v := range w.sel {
		stale[k] = v
	}
	for k, v := range stale { // an answer that changed after planning
		v.Output.Answer += " changed"
		v.AnswerSHA = v.Output.AnswerSHA()
		stale[k] = v
		break
	}
	if err := judge.Register(dir, b, plan, ps, stale, o); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("stale answer sha registered: %v", err)
	}
	tampered := append([]judge.BlindPacket(nil), ps...)
	tampered[0].Answer += "!"
	if err := judge.Register(dir, b, plan, tampered, w.sel, o); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("tampered packet registered: %v", err)
	}
	bad := o
	bad.ProfileBytes = []byte(`{"profile":"another"}`)
	if err := judge.Register(dir, b, plan, ps, w.sel, bad); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("profile bytes that are not the judge identity: %v", err)
	}
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	foreign := plan
	foreign.Links = append([]judge.PacketLink(nil), plan.Links...)
	foreign.Links[0].TaskID = "raw/q999"
	if _, err := judge.Run(context.Background(), dir, b, foreign, ps, w.sel, o); err == nil {
		t.Fatal("a foreign task key ran")
	}
	if _, err := judge.Run(context.Background(), dir, b, plan, ps, stale, o); err == nil {
		t.Fatal("a stale answer ran")
	}
	if b.callCount() != 0 {
		t.Fatalf("%d calls before refusal", b.callCount())
	}
	// no allocation: no run
	if err := judge.Register(t.TempDir(), b, plan, ps, w.sel, judge.RunOptions{ProfileBytes: profileBytes}); err == nil {
		t.Fatal("registered without an aggregate ledger")
	}
}

func TestR4IdentityMustMatchTheExecutedImplementation(t *testing.T) {
	for name, mut := range map[string]func(*judge.JudgeIdentity){
		"prompt":   func(i *judge.JudgeIdentity) { i.PromptSetSHA = h("old prompt") },
		"template": func(i *judge.JudgeIdentity) { i.InputTemplateSHA = h("old template") },
		"schema":   func(i *judge.JudgeIdentity) { i.SchemaSHA = h("old schema") },
		"parser":   func(i *judge.JudgeIdentity) { i.ParserSHA = h("old parser") },
		"retry":    func(i *judge.JudgeIdentity) { i.RetryPolicySHA = h("old retry") },
		"rubric":   func(i *judge.JudgeIdentity) { i.RubricSetSHA = h("old rubric") },
		"version":  func(i *judge.JudgeIdentity) { i.Version = "g3-judge/0" },
	} {
		w := newWorld(t, 1)
		mut(&w.id)
		b := newFakeJudge()
		o := opts(t)
		p, ps := w.build(t)
		dir := t.TempDir()
		if err := judge.Register(dir, b, p, ps, w.sel, o); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Fatalf("%s: registered under an old identity: %v", name, err)
		}
		if _, err := judge.Run(context.Background(), dir, b, p, ps, w.sel, o); err == nil || b.callCount() != 0 {
			t.Fatalf("%s: ran (%d calls) err=%v", name, b.callCount(), err)
		}
	}
}
