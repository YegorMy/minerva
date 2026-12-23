package judge_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// FPCoverage (E04, R4 + M083 condition 1): only for a policy v2 sample, separate from the gate.
// Tested is true only with an owner "no" on a substantive entry that has a current judge yes|no.

const fpNote = "FP on substantive errors not tested"

// newCalV2: 6 questions x 5 cells (2 abstained per cell), all 30 packets in a v2 sample, judge yes everywhere.
func newCalV2(t *testing.T) (*cal, []string, []string) {
	t.Helper()
	w := o2World(t, 6, 2)
	plan, _ := w.build(t)
	meta := w.meta(plan)
	plan, err := judge.SelectO2(plan, meta, judge.O2Policy{Version: 2, Cells: fiveCells, PerCell: 6, Core: 4}, key)
	if err != nil {
		t.Fatal(err)
	}
	c := &cal{w: w, plan: plan}
	var outs []judge.Outcome
	var substantive, abstained []string
	for _, l := range plan.Links {
		c.blinds = append(c.blinds, l.BlindID)
		outs = append(outs, judge.Outcome{TaskID: l.TaskID, JudgeID: plan.Judge.ID(), AnswerSHA: l.AnswerSHA, State: judge.StateYes})
		if meta[l.BlindID].Abstained {
			abstained = append(abstained, l.BlindID)
		} else {
			substantive = append(substantive, l.BlindID)
		}
	}
	c.in = judge.CalibrationInput{Plan: plan, Sample: plan.O2, Outcomes: outs, Meta: meta, Synthetic: judge.SyntheticResult{Run: true, Total: 8, Passed: 8}}
	return c, substantive, abstained
}

func label(ids []string, l string) []judge.OwnerLabel {
	var out []judge.OwnerLabel
	for _, id := range ids {
		out = append(out, judge.OwnerLabel{BlindID: id, Label: l})
	}
	return out
}

func (c *cal) setVerdict(blind string, s judge.OutcomeState) {
	for i, l := range c.plan.Links {
		if l.BlindID == blind {
			c.in.Outcomes[i].State = s
		}
	}
}

func TestFPCoverageNilForTheLegacyPolicyAndAbsentFromItsJSON(t *testing.T) {
	c := newCal(t)
	c.in.Owner = c.owner(30, "yes")
	got, err := judge.Calibrate(c.in)
	if err != nil || got.FPCoverage != nil {
		t.Fatalf("%+v %v", got.FPCoverage, err)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "fp_coverage") {
		t.Fatal("fp_coverage in a legacy Calibration")
	}
}

func TestFPCoverageVectors(t *testing.T) {
	c, sub, abst := newCalV2(t)
	if len(sub) != 20 || len(abst) != 10 {
		t.Fatalf("%d substantive %d abstained", len(sub), len(abst))
	}
	run := func(name string, owner []judge.OwnerLabel, want judge.FPCoverage) {
		t.Helper()
		c.in.Owner = owner
		got, err := judge.Calibrate(c.in)
		if err != nil || got.FPCoverage == nil {
			t.Fatalf("%s: %+v %v", name, got.FPCoverage, err)
		}
		fp := *got.FPCoverage
		if fp.Tested != want.Tested || fp.HumanNo != want.HumanNo || fp.FP != want.FP || fp.Decisive != want.Decisive || fp.Substantive != 20 {
			t.Errorf("%s: %+v want %+v", name, fp, want)
		}
		if fp.Tested && fp.Note != "" || !fp.Tested && fp.Note != fpNote {
			t.Errorf("%s: note %q", name, fp.Note)
		}
		if got.Gate.Passed != (got.OwnerDecisive >= 20 && got.OwnerAgree*10 >= got.OwnerDecisive*9) {
			t.Errorf("%s: the gate is no longer the gate: %+v", name, got.Gate)
		}
	}
	yes := label(sub, "yes")
	// owner=no, judge=no  => tested, FP 0
	c.setVerdict(sub[0], judge.StateNo)
	run("no/no", append([]judge.OwnerLabel{{BlindID: sub[0], Label: "no"}}, label(sub[1:], "yes")...), judge.FPCoverage{Tested: true, HumanNo: 1, Decisive: 20})
	// owner=no, judge=yes => tested, FP 1
	c.setVerdict(sub[0], judge.StateYes)
	run("no/yes", append([]judge.OwnerLabel{{BlindID: sub[0], Label: "no"}}, label(sub[1:], "yes")...), judge.FPCoverage{Tested: true, HumanNo: 1, FP: 1, Decisive: 20})
	// owner=no only with a judge verdict that cannot be used: HumanNo counts, FP is not tested
	for _, st := range []judge.OutcomeState{judge.StateUnknown, judge.StateUnparsed, judge.StateFailed, judge.StateUnrun} {
		c.setVerdict(sub[0], st)
		run("no/"+string(st), append([]judge.OwnerLabel{{BlindID: sub[0], Label: "no"}}, label(sub[1:], "yes")...), judge.FPCoverage{HumanNo: 1, Decisive: 20})
	}
	c.setVerdict(sub[0], judge.StateYes)
	// a stale outcome (answer sha moved) is not a usable verdict
	stale := c.in.Outcomes[0]
	for i, l := range c.plan.Links {
		if l.BlindID == sub[0] {
			c.in.Outcomes[i].AnswerSHA = "0000000000000000000000000000000000000000000000000000000000000000"
		}
	}
	run("no/stale", append([]judge.OwnerLabel{{BlindID: sub[0], Label: "no"}}, label(sub[1:], "yes")...), judge.FPCoverage{HumanNo: 1, Decisive: 20})
	_ = stale
	for i, l := range c.plan.Links {
		if l.BlindID == sub[0] {
			c.in.Outcomes[i].AnswerSHA = l.AnswerSHA
		}
	}
	// only owner=yes
	run("only yes", yes, judge.FPCoverage{Decisive: 20})
	// duplicates, out-of-sample ids and uncertain labels create no negative pair
	dup := append(label(sub[1:], "yes"), judge.OwnerLabel{BlindID: sub[0], Label: "no"}, judge.OwnerLabel{BlindID: sub[0], Label: "no"})
	run("duplicate no", dup, judge.FPCoverage{Decisive: 19})
	out := append(label(sub, "yes"), judge.OwnerLabel{BlindID: "b-not-in-the-sample", Label: "no"})
	run("out of sample no", out, judge.FPCoverage{Decisive: 20})
	unc := append([]judge.OwnerLabel{{BlindID: sub[0], Label: "uncertain"}}, label(sub[1:], "yes")...)
	run("uncertain", unc, judge.FPCoverage{Decisive: 19})
	// a "no" on an abstention is not a substantive error
	run("no on abstention", append(label(abst[:1], "no"), yes...), judge.FPCoverage{Decisive: 20})
}

// Sol N1: a policy v2 calibration needs metadata for EVERY selected entry. A missing entry used to
// read as a zero-value (substantive) one and could turn "not tested" into a tested false positive.
func TestFPCoverageRefusesAV2SampleWithMissingMetadata(t *testing.T) {
	c, sub, abst := newCalV2(t)
	c.in.Owner = append([]judge.OwnerLabel{{BlindID: abst[0], Label: "no"}}, label(sub, "yes")...)
	if got, err := judge.Calibrate(c.in); err != nil || got.FPCoverage == nil || got.FPCoverage.Tested {
		t.Fatalf("complete metadata: %+v %v", got.FPCoverage, err)
	}
	delete(c.in.Meta, abst[0]) // the abstention with owner=no / judge=yes loses its metadata
	if got, err := judge.Calibrate(c.in); err == nil {
		t.Fatalf("accepted: %+v", got.FPCoverage)
	}
	// legacy samples keep their behaviour: no metadata requirement
	l := newCal(t)
	l.in.Owner = l.owner(30, "yes")
	delete(l.in.Meta, l.blinds[0])
	if _, err := judge.Calibrate(l.in); err != nil {
		t.Fatalf("legacy sample with a missing metadata entry: %v", err)
	}
}
