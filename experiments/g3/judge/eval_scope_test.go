package judge_test

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// R3 / M083: the eval judge scope. The split of the frozen answer plan selects it; its calls cap is
// sealed as 3 x the SCHEDULED tasks. Cal stays on g3-cal-judge / 705.

// evalWorld is a world whose answer plan is the eval split; accepted keeps only some selected answers.
func evalWorld(t *testing.T, nq, accepted int) *world {
	t.Helper()
	w := newWorld(t, nq)
	w.ap.Suite.Split = "eval"
	if accepted < len(w.sel) {
		var ks []string
		for k := range w.sel {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks[accepted:] {
			delete(w.sel, k)
		}
	}
	return w
}

func rowOf(t *testing.T, dir, scope string) rundb.RunRow {
	t.Helper()
	d, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := d.Run(scope)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEvalPlanTakesTheEvalScopeAndTheScheduledCountFromTheAnswerPlan(t *testing.T) {
	w := evalWorld(t, 6, 12) // 30 scheduled tasks, 12 accepted
	plan, ps := w.build(t)
	if plan.BudgetScope != judge.EvalScope || plan.Scheduled != 30 || len(plan.Links) != 12 || len(ps) != 12 {
		t.Fatalf("scope %s scheduled %d links %d", plan.BudgetScope, plan.Scheduled, len(plan.Links))
	}
	cal := newWorld(t, 6)
	cp, _ := cal.build(t)
	b, _ := json.Marshal(cp)
	if cp.BudgetScope != judge.BudgetScope || cp.Scheduled != 0 || strings.Contains(string(b), "Scheduled") {
		t.Fatalf("cal plan: scope %s scheduled %d", cp.BudgetScope, cp.Scheduled)
	}
	// a reference plan is not part of eval
	if _, _, err := judge.BuildReferencePlan(w.g, w.qs, w.sel, w.ap, w.id, key); ident.CodeOf(err) != ident.CodeUsage {
		t.Errorf("reference plan for an eval answer plan: %v", err)
	}
}

func TestEvalScopeCapIsThreeTimesScheduledEvenWithFewAcceptedAnswers(t *testing.T) {
	w := evalWorld(t, 6, 9)
	plan, ps := w.build(t)
	dir := t.TempDir()
	o := opts(t)
	if err := judge.Register(dir, newFakeJudge(), plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, dir, judge.EvalScope)
	if r.CallsCap != 90 || r.Kind != "judge" {
		t.Fatalf("cap %d (3 x 30 scheduled expected)", r.CallsCap)
	}
	if got, err := judge.PlanCallsCap(dir, plan); err != nil || got != 90 {
		t.Fatalf("PlanCallsCap %d %v", got, err)
	}
	if _, err := judge.ScopeCallsCap(dir); err == nil {
		t.Error("the cal lookup read the eval scope")
	}
	cal := newWorld(t, 6)
	cp, cps := cal.build(t)
	cdir := t.TempDir()
	if err := judge.Register(cdir, newFakeJudge(), cp, cps, cal.sel, o); err != nil {
		t.Fatal(err)
	}
	if got, err := judge.ScopeCallsCap(cdir); err != nil || got != 705 {
		t.Fatalf("cal cap %d %v", got, err)
	}
	if rowOf(t, cdir, judge.BudgetScope).AllocationID == r.AllocationID {
		t.Error("eval and cal share an allocation id")
	}
}

func TestEvalScopeSealedCapRejectsResumeDriftAndStaysWithMoreVersionsOrAnswers(t *testing.T) {
	w := evalWorld(t, 6, 15)
	plan, ps := w.build(t)
	dir := t.TempDir()
	o := opts(t)
	b := newFakeJudge()
	if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
		t.Fatal(err)
	}
	// a lower cap changes the sealed run spec
	lower := o
	lower.CallsCap = 60
	if _, err := judge.Run(context.Background(), dir, b, plan, ps, w.sel, lower); ident.CodeOf(err) != ident.CodeIdentityDrift || b.callCount() != 0 {
		t.Errorf("resume with another cap: %v (%d calls)", err, b.callCount())
	}
	// a cap above 3 x scheduled is refused outright
	higher := o
	higher.CallsCap = 91
	if err := judge.Register(t.TempDir(), newFakeJudge(), plan, ps, w.sel, higher); err == nil {
		t.Error("a cap above 3 x scheduled accepted")
	}
	// more accepted answers (a later plan of the same schedule) do not move the sealed cap
	w2 := evalWorld(t, 6, 30)
	plan2, ps2 := w2.build(t)
	if plan2.Scheduled != 30 {
		t.Fatal("scheduled changed with the accepted count")
	}
	d2 := t.TempDir()
	if err := judge.Register(d2, newFakeJudge(), plan2, ps2, w2.sel, opts(t)); err != nil {
		t.Fatal(err)
	}
	if rowOf(t, d2, judge.EvalScope).CallsCap != rowOf(t, dir, judge.EvalScope).CallsCap {
		t.Error("the cap depends on the number of accepted answers")
	}
}

func TestEvalSchedulesAreValidatedBeforeAnyWriteOrAdmission(t *testing.T) {
	w := evalWorld(t, 6, 15)
	plan, ps := w.build(t)
	for name, n := range map[string]int{"zero": 0, "negative": -5, "overflow": math.MaxInt, "overflow edge": math.MaxInt/judge.MaxAttempts + 1, "below the links": 14} {
		bad := plan
		bad.Scheduled = n
		bad = judge.ResealPlanForTest(bad)
		dir := t.TempDir()
		b := newFakeJudge()
		if err := judge.Register(dir, b, bad, ps, w.sel, opts(t)); err == nil {
			t.Errorf("%s: registered", name)
		}
		if _, err := judge.Run(context.Background(), dir, b, bad, ps, w.sel, opts(t)); err == nil || b.callCount() != 0 {
			t.Errorf("%s: ran (%v, %d calls)", name, err, b.callCount())
		}
		if d, err := rundb.OpenReadOnly(dir); err == nil {
			if sc, _ := d.Scopes(); len(sc) != 0 {
				t.Errorf("%s: wrote scopes %v", name, sc)
			}
			d.Close()
		}
	}
	// an eval-only field in a legacy scope is refused too
	cal := newWorld(t, 6)
	cp, cps := cal.build(t)
	cp.Scheduled = 30
	cp = judge.ResealPlanForTest(cp)
	if err := judge.Register(t.TempDir(), newFakeJudge(), cp, cps, cal.sel, opts(t)); err == nil {
		t.Error("Scheduled in the cal scope accepted")
	}
}

// the eval scope next to an existing cal allocation, in ONE anthropic ledger: both counted, both settled
func TestEvalAndCalAllocationsShareOneLedgerAndSettleSeparately(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	f := anthropicFunding(t)
	run1 := func(w *world, dir string) judge.JudgePlan {
		w.id = judge.DefaultIdentity([]byte(haikuSettings))
		plan, ps := pricedPlan(t, w, p, table)
		o := apiOpts(t, haikuSettings, f, 10*usd, table)
		b := newAPIJudge(p)
		b.respond = func(string, int) runner.Completion { return apiOK("yes") }
		if err := judge.Register(dir, b, plan, ps, w.sel, o); err != nil {
			t.Fatal(err)
		}
		run(t, dir, b, plan, ps, w, o)
		return plan
	}
	calDir, evalDir := t.TempDir(), t.TempDir()
	calPlan := run1(newWorld(t, 2), calDir)
	evalW := evalWorld(t, 2, 6) // 10 scheduled, 6 accepted
	evalPlan := run1(evalW, evalDir)
	led := mustRead(t, f.LedgerPath)
	if strings.Count(led, `"kind":"allocation"`) != 2 || !strings.Contains(led, `"budget_scope":"g3-cal-judge"`) || !strings.Contains(led, `"budget_scope":"`+judge.EvalScope+`"`) {
		t.Fatalf("one ledger, two allocations expected: %s", led)
	}
	cs, err1 := judge.Status(calDir, calPlan)
	es, err2 := judge.Status(evalDir, evalPlan)
	if err1 != nil || err2 != nil || cs.Calls != 10 || es.Calls != 6 || cs.CallsCap != 705 || es.CallsCap != 30 || es.Exposure == nil || cs.Exposure == nil {
		t.Fatalf("cal %+v eval %+v (%v %v)", cs, es, err1, err2)
	}
	// settle the eval allocation: the cal one stays open
	d, err := rundb.Open(evalDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := d.Settle(judge.EvalScope, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := rundb.SettleAllocation(r, r.Funding, "report-sha", t0); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if es, _ = judge.Status(evalDir, evalPlan); es.AllocationState != rundb.AllocClosed {
		t.Errorf("eval not closed: %+v", es)
	}
	if cs, _ = judge.Status(calDir, calPlan); cs.AllocationState != rundb.AllocOpen {
		t.Errorf("settling eval closed cal: %+v", cs)
	}
	led = mustRead(t, f.LedgerPath)
	if strings.Count(led, `"kind":"settlement"`) != 1 || strings.Count(led, `"kind":"allocation"`) != 2 {
		t.Errorf("ledger after settling eval: %s", led)
	}
}

// E05: the sealed r2 result (JudgeID of the v3 profile, CasesSHA b2db506a..., 16/16) is reusable only as it is.
func TestEvalSyntheticReuseAcceptsTheExactBindingOnly(t *testing.T) {
	if got := judge.SyntheticCasesSHA(); string(got) != "b2db506aa81d318e023ac483eed2b6c8516281eed1643627916eb134fdffbe96" {
		t.Fatalf("CasesSHA moved: %s", got)
	}
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 3, haikuSettings)
	plan, _ := pricedPlan(t, w, p, table)
	good := judge.SyntheticResult{Run: true, Total: 16, Passed: 16, JudgeID: plan.Judge.ID(), CasesSHA: judge.SyntheticCasesSHA()}
	if err := calibrateWith(t, w, plan, good); err != nil {
		t.Fatalf("exact binding refused: %v", err)
	}
	other := good
	other.JudgeID = judge.DefaultIdentity([]byte(sonnetSettings)).ID()
	wrongCases := good
	wrongCases.CasesSHA = ident.HashBytes([]byte("other cases"))
	short := good
	short.Total, short.Passed = 15, 15
	for name, s := range map[string]judge.SyntheticResult{"another judge id": other, "another case set": wrongCases, "15 of 16 cases": short} {
		if err := calibrateWith(t, w, plan, s); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s: %v", name, err)
		}
	}
}
