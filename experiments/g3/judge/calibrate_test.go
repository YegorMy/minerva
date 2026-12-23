package judge_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/runner"
)

// G12 (renderer/parser synthetic): the pre-written critical cases go through the real
// renderer, a fake judge and the real parser. This proves the plumbing only. It does NOT
// prove that the rubric is semantically valid: that is what calibration against the owner's
// labels is for.
func TestG12SyntheticCasesThroughRendererAndParser(t *testing.T) {
	cases, err := judge.SyntheticCases()
	if err != nil || len(cases) < 6 {
		t.Fatalf("synthetic cases: %d %v", len(cases), err)
	}
	b := newFakeJudge()
	b.respond = func(blind string, n int) runner.Completion {
		for _, c := range cases {
			if c.Packet.BlindID == blind {
				return raw(string(verdictJSON(c.Expected)))
			}
		}
		return failed(runner.CodeTransport)
	}
	res, err := judge.RunSynthetic(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Run || res.Total != len(cases) || res.Passed != len(cases) || len(res.Failures) != 0 || res.SemanticClaim {
		t.Fatalf("%+v", res)
	}
	if b.callCount() != len(cases) {
		t.Fatalf("%d calls for %d cases", b.callCount(), len(cases))
	}
	// a judge that flips one critical case is reported by name and fails the synthetic gate
	b2 := newFakeJudge()
	b2.respond = func(blind string, n int) runner.Completion {
		for _, c := range cases {
			if c.Packet.BlindID == blind {
				v := c.Expected
				if c.Name == cases[0].Name {
					v = map[string]string{"yes": "no", "no": "yes"}[v]
				}
				return raw(string(verdictJSON(v)))
			}
		}
		return failed(runner.CodeTransport)
	}
	res, _ = judge.RunSynthetic(context.Background(), b2)
	if res.Passed != len(cases)-1 || len(res.Failures) != 1 || res.Failures[0] != cases[0].Name {
		t.Fatalf("%+v", res)
	}
	// an unparsed or failed answer to a case is a failure, never a pass
	b3 := newFakeJudge()
	b3.respond = func(string, int) runner.Completion { return raw(`{"verdict":"maybe"}`) }
	res, _ = judge.RunSynthetic(context.Background(), b3)
	if res.Passed != 0 {
		t.Fatalf("unparsed counted as a pass: %+v", res)
	}
}

type cal struct {
	w      *world
	plan   judge.JudgePlan
	in     judge.CalibrationInput
	blinds []string
}

// newCal: 6 questions x 5 cells = 30 packets, all selected for O2, judge said yes everywhere.
func newCal(t *testing.T) *cal {
	t.Helper()
	w := newWorld(t, 6)
	plan, _ := w.build(t)
	plan, err := judge.SelectO2(plan, w.meta(plan), judge.O2Policy{N: 30}, key)
	if err != nil {
		t.Fatal(err)
	}
	c := &cal{w: w, plan: plan}
	meta := w.meta(plan)
	var outs []judge.Outcome
	for _, l := range plan.Links {
		c.blinds = append(c.blinds, l.BlindID)
		outs = append(outs, judge.Outcome{TaskID: l.TaskID, JudgeID: plan.Judge.ID(), AnswerSHA: l.AnswerSHA, State: judge.StateYes})
	}
	c.in = judge.CalibrationInput{Plan: plan, Sample: plan.O2, Outcomes: outs, Meta: meta, Synthetic: judge.SyntheticResult{Run: true, Total: 8, Passed: 8}}
	return c
}

func (c *cal) owner(n int, label string) []judge.OwnerLabel {
	var ls []judge.OwnerLabel
	for _, b := range c.blinds[:n] {
		ls = append(ls, judge.OwnerLabel{BlindID: b, Label: label})
	}
	return ls
}

func TestG12GatePassesOnlyOnEnoughDecisiveHumanAgreement(t *testing.T) {
	c := newCal(t)
	c.in.Owner = c.owner(30, "yes")
	got, err := judge.Calibrate(c.in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Gate.Passed || got.Status != "calibrated" || got.OwnerDecisive != 30 || got.OwnerAgree != 30 || got.FinalJudge != c.plan.Judge.ID() {
		t.Fatalf("%+v", got)
	}
	// 27/30 = 90% passes; 26/30 does not: false positives are counted
	for _, tc := range []struct {
		no   int
		pass bool
	}{{3, true}, {4, false}} {
		ls := c.owner(30, "yes")
		for i := 0; i < tc.no; i++ {
			ls[i].Label = "no"
		}
		c.in.Owner = ls
		got, _ = judge.Calibrate(c.in)
		if got.Gate.Passed != tc.pass || got.FP != tc.no || got.OwnerAgree != 30-tc.no {
			t.Fatalf("no=%d: %+v", tc.no, got)
		}
		if !tc.pass && got.Status != "exploratory" {
			t.Fatalf("status %s", got.Status)
		}
	}
	// false negatives: judge said no, owner yes
	c2 := newCal(t)
	c2.in.Outcomes[0].State = judge.StateNo
	c2.in.Owner = c2.owner(30, "yes")
	got, _ = judge.Calibrate(c2.in)
	if got.FN != 1 || got.FP != 0 || got.OwnerAgree != 29 {
		t.Fatalf("%+v", got)
	}
}

func TestG12UnparsedStaysInTheDenominatorAndUncertainIsNotDecisive(t *testing.T) {
	c := newCal(t)
	for i := 0; i < 5; i++ {
		c.in.Outcomes[i].State = judge.StateUnparsed
	}
	c.in.Owner = c.owner(30, "yes")
	got, _ := judge.Calibrate(c.in)
	if got.Unparsed != 5 || got.OwnerDecisive != 30 || got.OwnerAgree != 25 || got.Gate.Passed {
		t.Fatalf("%+v", got)
	}
	c = newCal(t)
	ls := c.owner(30, "yes")
	for i := 0; i < 11; i++ {
		ls[i].Label = "uncertain"
	}
	c.in.Owner = ls
	got, _ = judge.Calibrate(c.in)
	if got.Uncertain != 11 || got.OwnerDecisive != 19 || got.Gate.Passed || !hasReason(got, "labels") {
		t.Fatalf("19 decisive labels must not pass: %+v", got)
	}
}

func hasReason(c judge.Calibration, word string) bool {
	for _, r := range c.Gate.Reasons {
		if strings.Contains(r, word) {
			return true
		}
	}
	return false
}

func TestG12DuplicateOutOfSampleStaleAndMissingLabelsCannotReachTheMinimum(t *testing.T) {
	c := newCal(t)
	ls := c.owner(19, "yes")                                              // 19 genuine
	ls = append(ls, judge.OwnerLabel{BlindID: c.blinds[0], Label: "yes"}) // duplicate of the first: both copies are ignored
	for i := 0; i < 6; i++ {
		ls = append(ls, judge.OwnerLabel{BlindID: fmt.Sprintf("b-outside%02d", i), Label: "yes"})
	}
	c.in.Owner = ls
	got, err := judge.Calibrate(c.in)
	if err != nil {
		t.Fatal(err)
	}
	if got.OwnerDecisive != 18 || got.Gate.Passed || len(got.Duplicates) != 1 || got.Duplicates[0] != c.blinds[0] || len(got.OutOfSample) != 6 {
		t.Fatalf("%+v", got)
	}
	if len(got.MissingSelected) != 30-18 {
		t.Fatalf("missing selected %d", len(got.MissingSelected))
	}
	// a stale judge outcome (answer sha changed) is not agreement
	c = newCal(t)
	c.in.Outcomes[0].AnswerSHA = h("another answer")
	c.in.Owner = c.owner(30, "yes")
	got, _ = judge.Calibrate(c.in)
	if got.OwnerAgree != 29 || len(got.Stale) != 1 || got.Missing != 1 {
		t.Fatalf("%+v", got)
	}
	// a missing judge outcome stays in the denominator
	c = newCal(t)
	c.in.Outcomes = c.in.Outcomes[1:]
	c.in.Owner = c.owner(30, "yes")
	got, _ = judge.Calibrate(c.in)
	if got.Missing != 1 || got.OwnerDecisive != 30 || got.OwnerAgree != 29 {
		t.Fatalf("%+v", got)
	}
	// an invalid label value is refused, not guessed
	c.in.Owner = []judge.OwnerLabel{{BlindID: c.blinds[0], Label: "probably"}}
	if _, err := judge.Calibrate(c.in); err == nil {
		t.Fatal("invalid label accepted")
	}
}

func TestG12SonnetNeverSatisfiesTheHumanGate(t *testing.T) {
	c := newCal(t)
	for _, b := range c.blinds {
		c.in.Sonnet = append(c.in.Sonnet, judge.SonnetLabel{BlindID: b, Label: "yes"})
	}
	got, _ := judge.Calibrate(c.in)
	if got.Gate.Passed || got.Status != "exploratory" || got.OwnerDecisive != 0 || got.SonnetAgree != 30 || !hasReason(got, "human") {
		t.Fatalf("%+v", got)
	}
	// Sonnet next to owner labels is kept separate and does not change the owner counts
	c.in.Owner = c.owner(30, "yes")
	c.in.Sonnet[0].Label = "no"
	got, _ = judge.Calibrate(c.in)
	if !got.Gate.Passed || got.SonnetAgree != 29 || got.OwnerAgree != 30 {
		t.Fatalf("%+v", got)
	}
}

func TestG12SyntheticFailureAndOpenRubricDefectKeepTheResultExploratory(t *testing.T) {
	c := newCal(t)
	c.in.Owner = c.owner(30, "yes")
	c.in.Synthetic = judge.SyntheticResult{Run: true, Total: 8, Passed: 7, Failures: []string{"assistant-advice-as-owner-decision"}}
	got, _ := judge.Calibrate(c.in)
	if got.Gate.Passed || !hasReason(got, "synthetic") {
		t.Fatalf("%+v", got)
	}
	c.in.Synthetic = judge.SyntheticResult{} // never run
	if got, _ = judge.Calibrate(c.in); got.Gate.Passed {
		t.Fatal("an unrun synthetic set passed")
	}
	c.in.Synthetic = judge.SyntheticResult{Run: true, Total: 8, Passed: 8}
	c.in.Defects = []judge.RubricDefect{{ID: "day-as-moment", Description: "repeatable error", Status: "open"}, {ID: "x", Status: "closed"}}
	got, _ = judge.Calibrate(c.in)
	if got.Gate.Passed || len(got.RubricDisposition) != 2 || !hasReason(got, "rubric") {
		t.Fatalf("%+v", got)
	}
	c.in.Defects[0].Status = "closed"
	if got, _ = judge.Calibrate(c.in); !got.Gate.Passed {
		t.Fatalf("closed defects must not block: %+v", got)
	}
	c.in.Defects[0].Status = "pending"
	if _, err := judge.Calibrate(c.in); err == nil {
		t.Fatal("unknown disposition accepted")
	}
}

func TestG12CalibrationRefusesForeignJudgeOrSample(t *testing.T) {
	c := newCal(t)
	c.in.Owner = c.owner(30, "yes")
	c.in.Outcomes[3].JudgeID = h("another judge")
	if _, err := judge.Calibrate(c.in); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("outcome of another judge: %v", err)
	}
	c = newCal(t)
	c.in.Sample.Selected = c.in.Sample.Selected[1:]
	if _, err := judge.Calibrate(c.in); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("sample that differs from the sealed one: %v", err)
	}
	c = newCal(t)
	c.in.Outcomes = append(c.in.Outcomes, c.in.Outcomes[0])
	if _, err := judge.Calibrate(c.in); ident.CodeOf(err) != ident.CodeDuplicateID {
		t.Fatalf("duplicate outcome: %v", err)
	}
}

func TestG12CategorySlicesAreReported(t *testing.T) {
	c := newCal(t)
	c.in.Owner = c.owner(30, "yes")
	got, _ := judge.Calibrate(c.in)
	for _, k := range []string{"cell:raw", "category:update", "category:absent", "abstained:true", "abstained:false", "answerability:absent_no_support"} {
		if s, ok := got.BySlice[k]; !ok || s.Decisive == 0 {
			t.Fatalf("slice %s missing: %+v", k, got.BySlice)
		}
	}
	total := 0
	for k, s := range got.BySlice {
		if strings.HasPrefix(k, "cell:") {
			total += s.Decisive
		}
	}
	if total != 30 {
		t.Fatalf("cell slices cover %d of 30", total)
	}
}
