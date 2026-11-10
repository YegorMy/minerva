package judge_test

import (
	"fmt"
	"testing"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/judge"
)

// G3 judge v2, D5: a policy change moves the judge identity and the packet hashes, and nothing
// else. The v1 identity is rebuilt from the legacy policy hashes.

func v1Identity(profile []byte) judge.JudgeIdentity {
	id := judge.DefaultIdentity(profile)
	id.PromptSetSHA, id.RubricSetSHA = ident.SHA256(v1PromptSetSHA), ident.SHA256(v1RubricSetSHA)
	return id
}

func TestJ2PolicyChangeKeepsBlindIdsAndTheO2SampleAndMovesTheJudgePlan(t *testing.T) {
	w := newWorld(t, 12)
	w.id = judge.DefaultIdentity(profileBytes)
	v2, ps2 := w.build(t)
	w.id = v1Identity(profileBytes)
	v1, ps1 := w.build(t)
	if v1.Judge.ID() == v2.Judge.ID() {
		t.Fatal("the v1 and v2 judge identities are equal")
	}
	if v1.AnswerPlanID != v2.AnswerPlanID || v1.SeedCommitment != v2.SeedCommitment || len(v1.Links) != len(v2.Links) || len(ps1) != len(ps2) {
		t.Fatal("the answer plan, the key commitment or the packet set changed")
	}
	if v1.JudgePlanID == v2.JudgePlanID {
		t.Error("the judge plan id did not change with the judge")
	}
	for i := range v1.Links {
		a, b := v1.Links[i], v2.Links[i]
		if a.BlindID != b.BlindID || a.TaskID != b.TaskID || a.AnswerSHA != b.AnswerSHA || a.GoldSHA != b.GoldSHA {
			t.Errorf("link %d: blind id, task, answer or gold changed", i)
		}
	}
	// the temporal packets render another rubric row, so their hashes move; the others do not
	moved, same := 0, 0
	for i := range ps1 {
		if v1.Links[i].PacketSHA != v2.Links[i].PacketSHA {
			moved++
			if ps1[i].Rubric == ps2[i].Rubric {
				t.Errorf("packet %d hash moved but its rubric did not", i)
			}
		} else {
			same++
		}
	}
	if moved == 0 || same == 0 {
		t.Errorf("packet hashes: %d moved, %d same", moved, same)
	}
	pol := judge.O2Policy{N: 8}
	s1, err1 := judge.SelectO2(v1, w.meta(v1), pol, key)
	s2, err2 := judge.SelectO2(v2, w.meta(v2), pol, key)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if fmt.Sprint(s1.O2) != fmt.Sprint(s2.O2) {
		t.Errorf("the O2 sample changed with the judge:\n%+v\n%+v", s1.O2, s2.O2)
	}
}

func TestJ2CalibrationRefusesTheV1SyntheticResultForTheV2Judge(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 3, haikuSettings)
	plan, _ := pricedPlan(t, w, p, table)
	cases, _ := judge.SyntheticCases()
	good := judge.SyntheticResult{Run: true, Total: len(cases), Passed: len(cases), JudgeID: plan.Judge.ID(), CasesSHA: judge.SyntheticCasesSHA()}
	if err := calibrateWith(t, w, plan, good); err != nil {
		t.Fatalf("a result bound to this judge and the v2 set: %v", err)
	}
	// the v1 result: this judge id, the legacy case set, ten cases
	old := judge.SyntheticResult{Run: true, Total: 10, Passed: 10, JudgeID: plan.Judge.ID(), CasesSHA: ident.SHA256(v1CasesSHA)}
	if err := calibrateWith(t, w, plan, old); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Errorf("the v1 synthetic result was accepted for the v2 judge: %v", err)
	}
	// the v1 judge's own result does not carry over either
	v1 := good
	v1.JudgeID = v1Identity([]byte(haikuSettings)).ID()
	if err := calibrateWith(t, w, plan, v1); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Errorf("the v1 judge's result was accepted for the v2 judge: %v", err)
	}
}
