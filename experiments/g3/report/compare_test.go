package report_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/report"
	"github.com/YegorMy/minerva/experiments/g3/store"
)

const answerSentinel = "ANSWER-SENTINEL-report"

func h(s string) ident.SHA256 { return ident.HashBytes([]byte(s)) }

func cellName(k store.CellKey) string {
	if k.Arm == store.ArmRaw {
		return "raw"
	}
	return string(k.Arm) + "-" + string(k.Extractor)
}

var (
	cRaw  = store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	cMemT = store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtTerra}
	cMemL = store.CellKey{Arm: store.ArmMemory, Extractor: store.ExtLuna}
	cHybT = store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}
	cHybL = store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}
)

type fx struct {
	nq   int
	snap report.ExecutionSnapshot
	jp   judge.JudgePlan
	outs map[string]*judge.Outcome // by task id
	pol  report.ComparisonPolicy
}

func i64(v int64) *int64 { return &v }

// newFx: nq questions x five cal cells, every answer accepted with a judge "yes" outcome.
func newFx(t *testing.T, nq int) *fx {
	t.Helper()
	f := &fx{nq: nq, outs: map[string]*judge.Outcome{}}
	ap := answer.AnswerPlan{PlanID: h("answer-plan"), Suite: question.SuitePin{Split: "cal", Denominator: nq}}
	jid := judge.DefaultIdentity([]byte(`{"p":"haiku"}`))
	f.jp = judge.JudgePlan{AnswerPlanID: ap.PlanID, Judge: jid, BudgetScope: judge.BudgetScope}
	for _, c := range store.CalCells() {
		for i := 0; i < nq; i++ {
			qid := question.OpaqueID(fmt.Sprintf("q%03d", i+1))
			id := answer.TaskIDFor(cellName(c), string(qid))
			ap.Tasks = append(ap.Tasks, answer.PlanTask{TaskID: id, Cell: c, Question: qid, State: answer.StateAccepted})
			out := answer.Output{Answer: answerSentinel + id, Citations: []string{"c001"}}
			sel := &answer.SelectedAnswer{TaskID: id, AttemptID: id + "/a1", Output: out, AnswerSHA: out.AnswerSHA(), OutputSHA: h("o" + id)}
			f.snap.Tasks = append(f.snap.Tasks, report.TaskExec{TaskID: id, Cell: c, State: answer.StateAccepted, Selected: sel,
				Attempts: []report.AttemptAccount{{ID: id + "/a1", N: 1, Status: "accepted", CostKnown: true, KnownPico: 10, LatencyMS: i64(100)}}})
			f.jp.Links = append(f.jp.Links, judge.PacketLink{BlindID: "b-" + id, TaskID: id, Cell: cellName(c), AnswerPlanID: ap.PlanID, AnswerSHA: sel.AnswerSHA})
			f.outs[id] = &judge.Outcome{TaskID: id, JudgeID: jid.ID(), AnswerSHA: sel.AnswerSHA, State: judge.StateYes}
		}
	}
	f.snap.Plan = ap
	f.snap.ExpectedJudgeID = jid.ID()
	f.jp.O2.SampleID = h("o2 sample")
	f.snap.Calibration = judge.Calibration{FinalJudge: jid.ID(), SampleID: f.jp.O2.SampleID, Status: "calibrated", Gate: judge.GateResult{Passed: true}}
	for _, g := range []string{"actor_time_loss", "source_first_omission", "scope_protocol_defect"} {
		f.snap.Guardrails = append(f.snap.Guardrails, report.GuardrailDisposition{ID: g, Status: "closed"})
	}
	f.pol = report.DefaultPolicy(ap)
	return f
}

// stages is a complete, bound set of stage costs: one extraction per extractor plus an index and a
// retrieval stage for all five cells (measured zero cost and latency).
func (f *fx) stages(extTerra, extLuna int64, latTerra, latLuna *int64) []report.StageCost {
	all := store.CalCells()
	return []report.StageCost{
		{ID: "ext-terra", Stage: "extraction", Cells: []store.CellKey{cMemT, cHybT}, KnownPico: extTerra, LatencyMS: latTerra, InputSHA: h("ext-terra")},
		{ID: "ext-luna", Stage: "extraction", Cells: []store.CellKey{cMemL, cHybL}, KnownPico: extLuna, LatencyMS: latLuna, InputSHA: h("ext-luna")},
		{ID: "index", Stage: "index", Cells: all, LatencyMS: i64(0), InputSHA: h("index")},
		{ID: "retrieval", Stage: "retrieval", Cells: all, LatencyMS: i64(0), InputSHA: h("retrieval")},
	}
}

func (f *fx) task(cell store.CellKey, i int) string {
	return answer.TaskIDFor(cellName(cell), fmt.Sprintf("q%03d", i+1))
}

func (f *fx) setJudge(cell store.CellKey, i int, s judge.OutcomeState) {
	f.outs[f.task(cell, i)].State = s
}

func (f *fx) setAnswer(cell store.CellKey, i int, s answer.TaskState) {
	id := f.task(cell, i)
	for k := range f.snap.Tasks {
		if f.snap.Tasks[k].TaskID == id {
			f.snap.Tasks[k].State = s
			f.snap.Tasks[k].Selected = nil
			if s == answer.StateFailed || s == answer.StateUnknown {
				f.snap.Tasks[k].Attempts[0].Status = string(s)
			} else {
				f.snap.Tasks[k].Attempts = nil
			}
			delete(f.outs, id)
		}
	}
}

func (f *fx) compare(t *testing.T) (report.Report, error) {
	t.Helper()
	var outs []judge.Outcome
	for _, l := range f.jp.Links {
		if o, ok := f.outs[l.TaskID]; ok {
			outs = append(outs, *o)
		}
	}
	return report.Compare(f.pol, f.snap, f.jp, outs, nil)
}

func (f *fx) must(t *testing.T) report.Report {
	t.Helper()
	r, err := f.compare(t)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func cellRow(t *testing.T, r report.Report, c store.CellKey) report.CellRow {
	t.Helper()
	for _, x := range r.Cells {
		if x.Cell == c {
			return x
		}
	}
	t.Fatalf("no row for %v", c)
	return report.CellRow{}
}

func TestG13EveryScheduledTaskStaysInTheDenominator(t *testing.T) {
	f := newFx(t, 6)
	f.setAnswer(cMemL, 0, answer.StateFailed)
	f.setAnswer(cMemL, 1, answer.StateBudgetBlocked)
	f.setAnswer(cMemL, 2, answer.StateRetrievalFailed)
	f.setAnswer(cMemL, 3, answer.StateUnknown)
	f.setAnswer(cMemL, 4, answer.StateUnrun)
	f.setJudge(cMemL, 5, judge.StateNo)
	r := f.must(t)
	if r.TotalTasks != 30 {
		t.Fatalf("total %d", r.TotalTasks)
	}
	m := cellRow(t, r, cMemL)
	if m.Scheduled != 6 || m.Attempted != 3 || m.Valid != 1 || m.AnswerFailed != 1 || m.BudgetStopped != 1 || m.RetrievalFailed != 1 || m.AnswerUnknown != 1 || m.AnswerUnrun != 1 {
		t.Fatalf("answer side %+v", m)
	}
	if m.Eligible != 1 || m.JudgeNo != 1 || m.JudgeYes != 0 || m.Correct != 0 {
		t.Fatalf("judge side %+v", m)
	}
	if h := cellRow(t, r, cHybT); h.Scheduled != 6 || h.Correct != 6 || h.JudgeYes != 6 || h.Eligible != 6 {
		t.Fatalf("%+v", h)
	}
	sum := 0
	for _, c := range r.Cells {
		sum += c.Scheduled
	}
	if sum != r.TotalTasks || len(r.Cells) != 5 {
		t.Fatalf("raw or any cell counted twice: %d cells, %d scheduled", len(r.Cells), sum)
	}
}

func TestG13JudgeStatesAreNeverMergedIntoNoAndGiveARange(t *testing.T) {
	f := newFx(t, 8)
	f.setJudge(cHybT, 0, judge.StateNo)
	f.setJudge(cHybT, 1, judge.StateUnparsed)
	f.setJudge(cHybT, 2, judge.StateFailed)
	f.setJudge(cHybT, 3, judge.StateUnknown)
	f.setJudge(cHybT, 4, judge.StateUnrun)
	f.setJudge(cHybT, 5, judge.StateBudgetBlocked)
	delete(f.outs, f.task(cHybT, 6)) // no outcome at all: stays in the denominator as unrun
	r := f.must(t)
	c := cellRow(t, r, cHybT)
	if c.JudgeNo != 1 || c.JudgeUnparsed != 1 || c.JudgeFailed != 1 || c.JudgeUnknown != 1 || c.JudgeUnrun != 2 || c.JudgeBudget != 1 || c.JudgeYes != 1 {
		t.Fatalf("%+v", c)
	}
	if c.Scheduled != 8 || c.Correct != 1 || c.CorrectLow != 1 || c.CorrectHigh != 7 {
		t.Fatalf("range %+v", c)
	}
	// correct over judged is a separate, conditional figure
	if c.CorrectOverJudged == nil || *c.CorrectOverJudged != 0.5 {
		t.Fatalf("over judged %v", c.CorrectOverJudged)
	}
}

func TestG13PairedWinsLossesTiesAndMissingAreByQuestion(t *testing.T) {
	f := newFx(t, 6)
	f.setJudge(cHybT, 0, judge.StateNo) // loss for hybrid-terra vs hybrid-luna
	f.setJudge(cHybL, 1, judge.StateNo) // win
	f.setJudge(cHybT, 2, judge.StateNo) // tie (no/no)
	f.setJudge(cHybL, 2, judge.StateNo)
	f.setJudge(cHybL, 3, judge.StateUnparsed) // missing
	f.setAnswer(cHybT, 4, answer.StateFailed) // missing (no answer)
	r := f.must(t)
	var p *report.PairRow
	for i := range r.Pairs {
		if r.Pairs[i].A == cHybT && r.Pairs[i].B == cHybL {
			p = &r.Pairs[i]
		}
	}
	if p == nil {
		t.Fatalf("pair missing: %+v", r.Pairs)
	}
	if p.Wins != 1 || p.Losses != 1 || p.Ties != 2 || p.Missing != 2 || p.Wins+p.Losses+p.Ties+p.Missing != 6 {
		t.Fatalf("%+v", p)
	}
}

func TestG13DifferentFinalJudgesAreRefused(t *testing.T) {
	f := newFx(t, 3)
	f.outs[f.task(cRaw, 0)].JudgeID = h("another judge")
	if _, err := f.compare(t); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("outcome of another judge: %v", err)
	}
	f = newFx(t, 3)
	f.snap.ExpectedJudgeID = h("another judge")
	if _, err := f.compare(t); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("expected judge differs from the plan's: %v", err)
	}
	f = newFx(t, 3)
	f.snap.Calibration.FinalJudge = h("another judge")
	if _, err := f.compare(t); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("calibration of another judge: %v", err)
	}
}

func TestG13StaleExtraAndDuplicateOutcomesAreRefused(t *testing.T) {
	f := newFx(t, 3)
	f.outs[f.task(cRaw, 0)].AnswerSHA = h("stale")
	if _, err := f.compare(t); err == nil {
		t.Fatal("stale answer sha accepted")
	}
	f = newFx(t, 3)
	var outs []judge.Outcome
	for _, l := range f.jp.Links {
		outs = append(outs, *f.outs[l.TaskID])
	}
	extra := outs[0]
	extra.TaskID = "raw/q999"
	if _, err := report.Compare(f.pol, f.snap, f.jp, append(outs, extra), nil); err == nil {
		t.Fatal("outcome of an unknown task accepted")
	}
	if _, err := report.Compare(f.pol, f.snap, f.jp, append(outs, outs[0]), nil); ident.CodeOf(err) != ident.CodeDuplicateID {
		t.Fatalf("duplicate outcome: %v", err)
	}
	f.jp.AnswerPlanID = h("other plan")
	if _, err := report.Compare(f.pol, f.snap, f.jp, outs, nil); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("judge plan of another answer plan: %v", err)
	}
}

func TestG13FailedOrUnknownAnswerHasNoSelectedAnswerAndCoverageNeverCountsAsCorrect(t *testing.T) {
	f := newFx(t, 3)
	f.setJudge(cRaw, 0, judge.StateNo)
	var cov []report.CoverageRow
	for _, l := range f.jp.Links {
		cov = append(cov, report.CoverageRow{TaskID: l.TaskID, Applicable: true, BytesCovered: 10, BytesRequired: 10, CompleteGroup: true})
	}
	var outs []judge.Outcome
	for _, l := range f.jp.Links {
		outs = append(outs, *f.outs[l.TaskID])
	}
	r, err := report.Compare(f.pol, f.snap, f.jp, outs, cov)
	if err != nil {
		t.Fatal(err)
	}
	c := cellRow(t, r, cRaw)
	if c.Correct != 2 || c.JudgeNo != 1 || c.Coverage.Applicable != 3 || c.Coverage.CompleteGroups != 3 {
		t.Fatalf("full coverage must not turn a no into a yes: %+v", c)
	}
	// coverage for a task that is not in the plan is refused
	if _, err := report.Compare(f.pol, f.snap, f.jp, outs, append(cov, report.CoverageRow{TaskID: "raw/q404"})); err == nil {
		t.Fatal("coverage of an unknown task accepted")
	}
}

func TestG13S1SelectionAndTieBreaks(t *testing.T) {
	// hybrid correct/47 decides; memory-only and raw do not take part in the choice
	f := newFx(t, 5)
	f.setJudge(cHybL, 0, judge.StateNo)
	f.setJudge(cMemT, 0, judge.StateNo)
	r := f.must(t)
	if r.Selection.Status != "Chosen" || r.Selection.Winner == nil || *r.Selection.Winner != cHybT || !r.Selection.Calibrated {
		t.Fatalf("%+v", r.Selection)
	}
	// equal correct: the lower measured full cost wins
	f = newFx(t, 5)
	f.snap.Stage = f.stages(500, 300, i64(0), i64(0))
	r = f.must(t)
	if r.Selection.Status != "Chosen" || *r.Selection.Winner != cHybL || r.Selection.Reason != "tie_break_cost" {
		t.Fatalf("%+v", r.Selection)
	}
	hl, ht := cellRow(t, r, cHybL), cellRow(t, r, cHybT)
	if ht.FullCostKnownPico != 500+5*10 || hl.FullCostKnownPico != 300+5*10 || ht.CostUnknown || hl.CostUnknown {
		t.Fatalf("full cost %+v %+v", ht, hl)
	}
	// unknown cost cannot win a tie, nor can it lose by default: inconclusive
	f.snap.Stage[1].Unknown = true
	r = f.must(t)
	if r.Selection.Status != "Inconclusive" || r.Selection.Winner != nil || r.Selection.Reason != "cost_unknown" {
		t.Fatalf("%+v", r.Selection)
	}
	if c := cellRow(t, r, cHybL); !c.CostUnknown || c.FullCostKnownPico != 300+5*10 {
		t.Fatalf("the known part stays visible next to the unknown flag: %+v", c)
	}
	// an attempt with unknown cost is the same
	f = newFx(t, 5)
	for k := range f.snap.Tasks {
		if f.snap.Tasks[k].Cell == cHybT {
			f.snap.Tasks[k].Attempts[0].CostKnown, f.snap.Tasks[k].Attempts[0].UnknownReservePico = false, 99
			break
		}
	}
	if r = f.must(t); r.Selection.Status != "Inconclusive" {
		t.Fatalf("%+v", r.Selection)
	}
	// equal cost: latency decides; unknown latency cannot decide
	f = newFx(t, 5)
	f.snap.Stage = f.stages(1, 1, i64(900), i64(400))
	r = f.must(t)
	if r.Selection.Status != "Chosen" || *r.Selection.Winner != cHybL || r.Selection.Reason != "tie_break_latency" {
		t.Fatalf("%+v", r.Selection)
	}
	f.snap.Stage[1].LatencyMS = nil
	if r = f.must(t); r.Selection.Status != "Inconclusive" || r.Selection.Reason != "latency_unknown" {
		t.Fatalf("%+v", r.Selection)
	}
	// a perfect tie stays a tie
	f = newFx(t, 5)
	f.snap.Stage = f.stages(0, 0, i64(0), i64(0))
	if r = f.must(t); r.Selection.Status != "Tie" || r.Selection.Winner != nil {
		t.Fatalf("%+v", r.Selection)
	}
	// an incomplete schedule cannot win
	f = newFx(t, 5)
	f.setAnswer(cHybT, 4, answer.StateBudgetBlocked)
	if r = f.must(t); *r.Selection.Winner != cHybL {
		t.Fatalf("%+v", r.Selection)
	}
}

func TestG13StatusIsExploratoryWithoutAPassedHumanGateAndConditionalWithOpenGuardrails(t *testing.T) {
	f := newFx(t, 4)
	f.setJudge(cHybL, 0, judge.StateNo)
	f.snap.Guardrails = []report.GuardrailDisposition{{ID: "actor_time_loss", Status: "closed"}, {ID: "source_first_omission", Status: "closed"}, {ID: "scope_protocol_defect", Status: "closed"}}
	if r := f.must(t); r.Selection.Status != "Chosen" || !r.Selection.Calibrated || len(r.Selection.ConditionalOn) != 0 {
		t.Fatalf("%+v", r.Selection)
	}
	f.snap.Guardrails[1].Status = "open"
	r := f.must(t)
	if r.Selection.Status != "Conditional" || len(r.Selection.ConditionalOn) != 1 || r.Selection.ConditionalOn[0] != "source_first_omission" || r.Selection.Winner == nil {
		t.Fatalf("%+v", r.Selection)
	}
	if len(r.Guardrails) != 3 {
		t.Fatalf("dispositions must be shown: %+v", r.Guardrails)
	}
	// a required guardrail with no disposition counts as open
	f.snap.Guardrails = nil
	if r = f.must(t); r.Selection.Status != "Conditional" || len(r.Selection.ConditionalOn) != 3 {
		t.Fatalf("%+v", r.Selection)
	}
	// no passed gate (for example only Sonnet labels): exploratory, whatever else holds
	f.snap.Calibration.Gate.Passed, f.snap.Calibration.Status = false, "exploratory"
	if r = f.must(t); r.Selection.Status != "Exploratory" || r.Selection.Calibrated {
		t.Fatalf("%+v", r.Selection)
	}
	f.snap.Calibration = judge.Calibration{}
	if r, err := f.compare(t); err != nil || r.Selection.Status != "Exploratory" {
		t.Fatalf("no calibration at all: %v %+v", err, r.Selection)
	}
}

func TestG13ReportCarriesNoAnswerTextAndIsDeterministic(t *testing.T) {
	f := newFx(t, 3)
	a, b := f.must(t), f.must(t)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) || strings.Contains(string(ja), answerSentinel) {
		t.Fatalf("report is not deterministic or leaks answers")
	}
	if a.JudgeID != f.jp.Judge.ID() || a.PlanID != f.snap.Plan.PlanID || a.PolicyID == "" {
		t.Fatalf("%+v", a)
	}
}

func TestMissingStagesAreUnknownNotZeroAndMeasuredZeroIsKnown(t *testing.T) {
	f := newFx(t, 3)
	r := f.must(t)
	for _, c := range r.Cells {
		if !c.CostUnknown || c.LatencyMS != nil {
			t.Fatalf("no stage inputs must be unknown: %+v", c)
		}
	}
	f.snap.Stage = f.stages(0, 0, i64(0), i64(0))
	r = f.must(t)
	for _, c := range r.Cells {
		if c.CostUnknown || c.LatencyMS == nil {
			t.Fatalf("an explicit measured zero is known: %+v", c)
		}
	}
	if r.Selection.Status != "Tie" {
		t.Fatalf("%+v", r.Selection)
	}
	// raw needs index and retrieval only; dropping retrieval makes it unknown, the rest stay known
	f.snap.Stage[3].Cells = []store.CellKey{cMemT, cMemL, cHybT, cHybL}
	r = f.must(t)
	if !cellRow(t, r, cRaw).CostUnknown || cellRow(t, r, cHybT).CostUnknown {
		t.Fatalf("%+v", r.Cells)
	}
}

func TestR2StageCostEdgeCases(t *testing.T) {
	bad := map[string]func([]report.StageCost){
		"empty id": func(s []report.StageCost) { s[0].ID = "" },
		"no cells": func(s []report.StageCost) { s[0].Cells = nil },
		"foreign":  func(s []report.StageCost) { s[0].Cells = []store.CellKey{{Arm: store.ArmHybrid, Extractor: "other"}} },
		"neg lat":  func(s []report.StageCost) { s[0].LatencyMS = i64(-1) },
		"overflow": func(s []report.StageCost) {
			s[0].KnownPico, s[2].KnownPico = 1<<62, 1<<62
			s[2].Cells = s[0].Cells
			s[3].KnownPico = 1 << 62
			s[3].Cells = s[0].Cells
		},
		"short hash": func(s []report.StageCost) { s[0].InputSHA = "abc" },
	}
	for name, mut := range bad {
		f := newFx(t, 3)
		f.snap.Stage = f.stages(1, 1, i64(1), i64(1))
		mut(f.snap.Stage)
		if _, err := f.compare(t); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestR3CalibrationBoundToTheExactSample(t *testing.T) {
	f := newFx(t, 3)
	f.setJudge(cHybL, 0, judge.StateNo)
	if r := f.must(t); !r.Selection.Calibrated {
		t.Fatalf("matching sample: %+v", r.Selection)
	}
	f.snap.Calibration.SampleID = h("previous sample")
	if _, err := f.compare(t); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("foreign sample: %v", err)
	}
	f.snap.Calibration.SampleID = ""
	if r, err := f.compare(t); err != nil || r.Selection.Calibrated || r.Selection.Status != "Exploratory" {
		t.Fatalf("a calibration with no sample identity is not calibrated: %v %+v", err, r.Selection)
	}
	f = newFx(t, 3)
	f.jp.O2 = judge.O2SampleManifest{}
	if _, err := f.compare(t); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("a calibration of a sample the plan does not hold: %v", err)
	}
	f.snap.Calibration = judge.Calibration{}
	if r, err := f.compare(t); err != nil || r.Selection.Calibrated {
		t.Fatalf("a plan with no sealed sample cannot be calibrated: %v %+v", err, r.Selection)
	}
}

func TestR2SharingAcrossCellsAndStagesStaysLegitimate(t *testing.T) {
	f := newFx(t, 3)
	f.snap.Stage = f.stages(100, 150, i64(0), i64(0)) // index and retrieval are shared by all five cells
	r := f.must(t)
	if cellRow(t, r, cHybT).FullCostKnownPico != 100+3*10 || cellRow(t, r, cRaw).FullCostKnownPico != 3*10 {
		t.Fatalf("%+v", r.Cells)
	}
}
