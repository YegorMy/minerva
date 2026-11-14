package judge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/report"
	"aluna/minerva/runner"
)

// G3 judge v2, D5 (a)+(b): the cal judge scope with a v1-policy version already in it and the
// embedded v2 judge run on the same answer snapshot. The v1 version is written by the real
// Register/Run under the v1 policy bytes (testdata), so its rows have the shape the v1 binary wrote.
// Fakes, a real temporary SQLite and a real temporary ledger only.

type calEnv struct {
	t       *testing.T
	dir     string
	f       rundb.Funding
	table   []byte
	w       *world
	plan1   judge.JudgePlan
	ps1     []judge.BlindPacket
	plan2   judge.JudgePlan
	ps2     []judge.BlindPacket
	b1, b2  apiJudge
	o       judge.RunOptions
	rep1    judge.RunReport
	ledger1 string
}

func (e *calEnv) judgeBackend(verdict string) apiJudge {
	b := newAPIJudge(haikuProfile())
	b.respond = func(string, int) runner.Completion { return apiOK(verdict) }
	return b
}

// newCalEnv registers and runs the v1 version (every verdict "yes"), then builds the v2 plan.
func newCalEnv(t *testing.T) *calEnv {
	t.Helper()
	e := &calEnv{t: t, dir: t.TempDir(), f: anthropicFunding(t), table: priceTable(t, haikuProfile())}
	e.w = apiWorld(t, 3, haikuSettings)
	e.o = apiOpts(t, haikuSettings, e.f, 10*usd, e.table)
	e.b1 = e.judgeBackend("yes")
	instr, rub := mustReadBytes(t, "testdata/instructions-v1.txt"), mustReadBytes(t, "testdata/rubric-v1.json")
	judge.WithV1PolicyForTest(instr, rub, func() {
		e.w.id = judge.DefaultIdentity([]byte(haikuSettings))
		e.plan1, e.ps1 = pricedPlan(t, e.w, haikuProfile(), e.table)
		if err := judge.Register(e.dir, e.b1, e.plan1, e.ps1, e.w.sel, e.o); err != nil {
			t.Fatalf("register v1: %v", err)
		}
		e.rep1 = run(t, e.dir, e.b1, e.plan1, e.ps1, e.w, e.o)
	})
	if e.rep1.Yes != 15 || e.b1.callCount() != 15 {
		t.Fatalf("v1 run: %+v (%d calls)", e.rep1, e.b1.callCount())
	}
	e.ledger1 = mustRead(t, e.f.LedgerPath)
	e.w.id = judge.DefaultIdentity([]byte(haikuSettings))
	e.plan2, e.ps2 = pricedPlan(t, e.w, haikuProfile(), e.table)
	e.b2 = e.judgeBackend("no")
	return e
}

func (e *calEnv) taskRows() map[string]string {
	e.t.Helper()
	d, err := rundb.OpenReadOnly(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.Tasks(judge.BudgetScope)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]string{}
	for _, r := range rows {
		atts, _ := d.Attempts(r.TaskID)
		m[r.TaskID] = fmt.Sprintf("%s|%s|%s|%s|%d", r.Kind, r.State, r.RequestSHA, r.SelectedOutputSHA, len(atts))
	}
	return m
}

func (e *calEnv) outcomes(plan judge.JudgePlan) string {
	e.t.Helper()
	outs, err := judge.Outcomes(e.dir, plan)
	if err != nil {
		e.t.Fatal(err)
	}
	raw, _ := json.Marshal(outs)
	return string(raw)
}

func TestJ2PolicyChangeIsASecondVersionInTheSameCalJudgeScope(t *testing.T) {
	e := newCalEnv(t)
	if e.plan1.Judge.ID() != v1Identity([]byte(haikuSettings)).ID() {
		t.Fatal("the seeded version is not the v1 judge")
	}
	if e.plan1.Judge.ID() == e.plan2.Judge.ID() || e.plan1.AnswerPlanID != e.plan2.AnswerPlanID {
		t.Fatal("v1 and v2 must be two judges on one answer plan")
	}
	rowsBefore, outsBefore := e.taskRows(), e.outcomes(e.plan1)
	statusBefore, err := judge.Status(e.dir, e.plan1)
	if err != nil || statusBefore.Exposure == nil || statusBefore.Calls != 15 || statusBefore.CallsCap != 705 {
		t.Fatalf("v1 status %+v %v", statusBefore, err)
	}
	// the v2 judge registers and runs on the same snapshot
	if err := judge.Register(e.dir, e.b2, e.plan2, e.ps2, e.w.sel, e.o); err != nil {
		t.Fatalf("register v2: %v", err)
	}
	rep2 := run(t, e.dir, e.b2, e.plan2, e.ps2, e.w, e.o)
	if rep2.No != 15 || rep2.Yes != 0 || e.b2.callCount() != 15 {
		t.Fatalf("v2 report %+v (%d calls)", rep2, e.b2.callCount())
	}
	// v1 rows, outcomes and ledger lines are unchanged
	rowsAfter := e.taskRows()
	for k, v := range rowsBefore {
		if rowsAfter[k] != v {
			t.Errorf("v1 row %s changed", k)
		}
	}
	if e.outcomes(e.plan1) != outsBefore {
		t.Error("v1 outcomes changed")
	}
	if !strings.HasPrefix(mustRead(t, e.f.LedgerPath), e.ledger1) || strings.Count(mustRead(t, e.f.LedgerPath), `"kind":"allocation"`) != 1 {
		t.Error("v1 ledger lines changed or the allocation was written again")
	}
	// v2 marker and tasks were added next to v1's
	markers, judgeTasks := 0, 0
	for _, v := range rowsAfter {
		switch {
		case strings.HasPrefix(v, "judge-version|"):
			markers++
		case strings.HasPrefix(v, "judge|"):
			judgeTasks++
		}
	}
	if markers != 2 || judgeTasks != 30 {
		t.Errorf("%d markers, %d judge tasks", markers, judgeTasks)
	}
	// calls and cost are cumulative in the one scope; the cap is shared, not doubled
	st2, err := judge.Status(e.dir, e.plan2)
	if err != nil || st2.Calls != 30 || st2.CallsCap != 705 || st2.Exposure == nil || st2.Exposure.SettledPico != 2*statusBefore.Exposure.SettledPico {
		t.Fatalf("cumulative status %+v %v", st2, err)
	}
	// a repeated v2 run replays and sends nothing
	run(t, e.dir, e.b2, e.plan2, e.ps2, e.w, e.o)
	if e.b2.callCount() != 15 {
		t.Fatalf("repeat sent %d calls", e.b2.callCount()-15)
	}
}

func TestJ2ReportingPerPlanReturnsOnlyThatPlansVerdictsWithCumulativeScopeTotals(t *testing.T) {
	e := newCalEnv(t)
	if err := judge.Register(e.dir, e.b2, e.plan2, e.ps2, e.w.sel, e.o); err != nil {
		t.Fatal(err)
	}
	run(t, e.dir, e.b2, e.plan2, e.ps2, e.w, e.o)
	check := func(name string, plan judge.JudgePlan, want judge.OutcomeState) {
		outs, err := judge.Outcomes(e.dir, plan)
		if err != nil || len(outs) != 15 {
			t.Fatalf("%s: %d outcomes %v", name, len(outs), err)
		}
		for _, o := range outs {
			if o.State != want || o.JudgeID != plan.Judge.ID() || len(o.Attempts) != 1 {
				t.Errorf("%s: outcome %s state %s judge %s", name, o.TaskID, o.State, o.JudgeID)
			}
			if o.JudgeTask != judge.JudgeTaskKey(plan.AnswerPlanID, o.TaskID, plan.Judge.ID(), o.AnswerSHA) {
				t.Errorf("%s: outcome %s carries another judge's task key", name, o.TaskID)
			}
		}
		st, err := judge.Status(e.dir, plan)
		if err != nil {
			t.Fatal(err)
		}
		own := map[judge.OutcomeState]int{judge.StateYes: st.Yes, judge.StateNo: st.No}
		if own[want] != 15 || st.Total != 15 || st.Unrun != 0 {
			t.Errorf("%s: per-plan counts %+v", name, st)
		}
		if st.Calls != 30 || st.CallsCap != 705 || st.Exposure == nil || st.Exposure.SettledPico <= 0 {
			t.Errorf("%s: scope totals are not cumulative: %+v", name, st)
		}
	}
	check("v1 plan", e.plan1, judge.StateYes)
	check("v2 plan", e.plan2, judge.StateNo)
}

func TestJ2ThirdJudgeIDIsRefusedBeforeAnyTaskAllocationOrCall(t *testing.T) {
	e := newCalEnv(t)
	if err := judge.Register(e.dir, e.b2, e.plan2, e.ps2, e.w.sel, e.o); err != nil {
		t.Fatal(err)
	}
	run(t, e.dir, e.b2, e.plan2, e.ps2, e.w, e.o)
	rows, led := e.taskRows(), mustRead(t, e.f.LedgerPath)
	third := haikuSettingsReformatted // another runner profile: a third JudgeID
	w3 := apiWorld(t, 3, third)
	o3 := apiOpts(t, third, e.f, 10*usd, e.table)
	plan3, ps3 := pricedPlan(t, w3, haikuProfile(), e.table)
	b3 := e.judgeBackend("yes")
	err := judge.Register(e.dir, b3, plan3, ps3, w3.sel, o3)
	if ident.CodeOf(err) != ident.CodeUsage {
		t.Fatalf("third version: %v", err)
	}
	if _, err := judge.Run(context.Background(), e.dir, b3, plan3, ps3, w3.sel, o3); err == nil {
		t.Error("an unregistered third version ran")
	}
	after := e.taskRows()
	if b3.callCount() != 0 || len(after) != len(rows) || mustRead(t, e.f.LedgerPath) != led {
		t.Fatalf("a refused third version wrote or called (%d calls, %d rows)", b3.callCount(), len(after))
	}
}

func TestJ2ChangedFundingOrASettledAllocationRefuseWithZeroCalls(t *testing.T) {
	e := newCalEnv(t)
	if err := judge.Register(e.dir, e.b2, e.plan2, e.ps2, e.w.sel, e.o); err != nil {
		t.Fatal(err)
	}
	// changed funding terms: another stage cap, another ledger
	capped := e.o
	capped.StageCapPico = 20 * usd
	moved := e.o
	moved.Funding = anthropicFunding(t)
	for name, o := range map[string]judge.RunOptions{"raised cap": capped, "moved ledger": moved} {
		b := e.judgeBackend("no")
		if _, err := judge.Run(context.Background(), e.dir, b, e.plan2, e.ps2, e.w.sel, o); ident.CodeOf(err) != ident.CodeIdentityDrift || b.callCount() != 0 {
			t.Errorf("%s: %v (%d calls)", name, err, b.callCount())
		}
	}
	// a settled (closed) allocation admits nothing: the unrun v2 tasks become budget_blocked
	d, err := rundb.Open(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Settle(judge.BudgetScope, t0); err != nil {
		t.Fatal(err)
	}
	d.Close()
	b := e.judgeBackend("no")
	rep, _ := judge.Run(context.Background(), e.dir, b, e.plan2, e.ps2, e.w.sel, e.o)
	if b.callCount() != 0 || rep.BudgetBlocked != 15 || rep.No != 0 {
		t.Fatalf("settled allocation: %+v (%d calls)", rep, b.callCount())
	}
	if st, _ := judge.Status(e.dir, e.plan1); st.Calls != 15 || st.AllocationState != rundb.AllocClosed {
		t.Fatalf("v1 side after settle: %+v", st)
	}
}

// Compare takes the outcomes of the plan it is given: the v2 plan with the v2 outcomes reports,
// the v2 plan with v1 outcomes is refused (outcomes of another judge), and the cell rows carry
// only the verdicts of the judge asked for.
func TestJ2CompareByPlanSeesOnlyThatJudgesVerdicts(t *testing.T) {
	e := newCalEnv(t)
	if err := judge.Register(e.dir, e.b2, e.plan2, e.ps2, e.w.sel, e.o); err != nil {
		t.Fatal(err)
	}
	run(t, e.dir, e.b2, e.plan2, e.ps2, e.w, e.o)
	snap := report.ExecutionSnapshot{Plan: e.w.ap}
	for _, pt := range e.w.ap.Tasks {
		sel := e.w.sel[pt.TaskID]
		s := sel
		snap.Tasks = append(snap.Tasks, report.TaskExec{TaskID: pt.TaskID, Cell: pt.Cell, State: pt.State, Selected: &s,
			Attempts: []report.AttemptAccount{{ID: pt.TaskID + "/a1", N: 1, Status: "accepted", CostKnown: true, KnownPico: 10}}})
	}
	for _, g := range []string{"actor_time_loss", "source_first_omission", "scope_protocol_defect"} {
		snap.Guardrails = append(snap.Guardrails, report.GuardrailDisposition{ID: g, Status: "closed"})
	}
	pol := report.DefaultPolicy(e.w.ap)
	compare := func(plan judge.JudgePlan, outsOf judge.JudgePlan) (report.Report, error) {
		s := snap
		s.ExpectedJudgeID = plan.Judge.ID()
		s.Calibration = judge.Calibration{FinalJudge: plan.Judge.ID(), SampleID: plan.O2.SampleID, Status: "calibrated", Gate: judge.GateResult{Passed: true}}
		outs, err := judge.Outcomes(e.dir, outsOf)
		if err != nil {
			t.Fatal(err)
		}
		return report.Compare(pol, s, plan, outs, nil)
	}
	r2, err := compare(e.plan2, e.plan2)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := compare(e.plan1, e.plan1)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r2.Cells {
		if c.JudgeYes != 0 || c.JudgeNo != c.Eligible || c.Eligible == 0 {
			t.Errorf("v2 report counts a v1 yes as correct in %v: %+v", c.Cell, c)
		}
	}
	for _, c := range r1.Cells {
		if c.JudgeNo != 0 || c.JudgeYes != c.Eligible || c.Eligible == 0 {
			t.Errorf("v1 report lost its own verdicts in %v: %+v", c.Cell, c)
		}
	}
	if r1.JudgeID == r2.JudgeID {
		t.Error("the two reports carry the same judge id")
	}
	if _, err := compare(e.plan2, e.plan1); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Errorf("v1 outcomes under the v2 plan: %v", err)
	}
}
