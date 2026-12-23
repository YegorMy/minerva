package report_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// E06 on the existing compare at the eval size: 149 questions, five cells, 745 tasks. No selection
// rule is added (owner decision); these pin what compare already does at this size.

func TestE06CompareAtTheEvalSizePairedCountsBoundsAndTheUnchangedRule(t *testing.T) {
	f := newFx(t, 149)
	if len(f.snap.Tasks) != 745 {
		t.Fatalf("%d tasks", len(f.snap.Tasks))
	}
	// hybrid-terra: 2 no; hybrid-luna: 1 no and 3 unknown; both say no on question 0
	f.setJudge(cHybT, 0, judge.StateNo)
	f.setJudge(cHybT, 1, judge.StateNo)
	f.setJudge(cHybL, 0, judge.StateNo)
	for i := 2; i < 5; i++ {
		f.setJudge(cHybL, i, judge.StateUnknown)
	}
	r := f.must(t)
	if r.TotalTasks != 745 || len(r.Cells) != 5 {
		t.Fatalf("total %d cells %d", r.TotalTasks, len(r.Cells))
	}
	ht, hl := cellRow(t, r, cHybT), cellRow(t, r, cHybL)
	if ht.Scheduled != 149 || ht.Correct != 147 || ht.CorrectLow != 147 || ht.CorrectHigh != 147 || hl.Scheduled != 149 || hl.Correct != 145 || hl.CorrectLow != 145 || hl.CorrectHigh != 148 || hl.JudgeUnknown != 3 {
		t.Fatalf("bounds: terra %+v luna %+v", ht, hl)
	}
	// paired by question: q0 tie (no/no), q1 loss for terra (luna yes), q2-q4 missing (luna unknown), 144 ties
	for _, p := range r.Pairs {
		if p.A == cHybT && p.B == cHybL {
			if p.Wins != 0 || p.Losses != 1 || p.Ties != 145 || p.Missing != 3 {
				t.Fatalf("pair %+v", p)
			}
		}
	}
	// the choice is the existing one: the higher confirmed hybrid count wins even though the unresolved
	// completions of the other cell could overtake it (compare adds no completion-sensitivity rule)
	if r.Selection.Status != "Chosen" || r.Selection.Winner == nil || *r.Selection.Winner != cHybT {
		t.Fatalf("selection %+v", r.Selection)
	}
}

func TestE06DiagnosticCellsNeverChangeThePrimarySelection(t *testing.T) {
	f := newFx(t, 149)
	f.snap.Stage = f.stages(500, 300, i64(0), i64(0))
	base := f.must(t)
	for i := 0; i < 149; i++ { // wreck raw and both memory cells
		f.setJudge(cRaw, i, judge.StateNo)
		f.setJudge(cMemT, i, judge.StateNo)
		f.setJudge(cMemL, i, judge.StateUnknown)
	}
	for i := 0; i < 20; i++ {
		f.setAnswer(cMemT, i, answer.StateFailed)
	}
	r := f.must(t)
	if r.Selection.Winner == nil || base.Selection.Winner == nil || *r.Selection.Winner != *base.Selection.Winner || r.Selection.Reason != base.Selection.Reason || r.Selection.Status != base.Selection.Status {
		t.Fatalf("diagnostic cells moved the primary: %+v vs %+v", r.Selection, base.Selection)
	}
}

func TestE06UnknownCostOrLatencyAt149StaysInconclusive(t *testing.T) {
	f := newFx(t, 149)
	f.snap.Stage = f.stages(7, 7, i64(5), i64(5)) // equal correct, equal cost, equal latency: a tie
	if r := f.must(t); r.Selection.Status != "Tie" {
		t.Fatalf("%+v", r.Selection)
	}
	f.snap.Stage[1].Unknown = true
	if r := f.must(t); r.Selection.Status != "Inconclusive" || r.Selection.Reason != "cost_unknown" {
		t.Fatalf("%+v", r.Selection)
	}
}
