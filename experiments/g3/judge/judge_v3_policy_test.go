package judge_test

import (
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// G3 judge v3 (precedence wording): only the Time precision bullet of instructions.txt changes.

const (
	v2PromptSetSHA = "546bb88540d585f205a9bb871fa3ba7f8dc7b4332387da09554a7c4f99e51074"
	v2RubricSetSHA = "80370a1eef29eb8734a77b70d89fa5ad320dfed4e0e290edfd7be0851df3e18c"
	v2CasesSHA     = "b2db506aa81d318e023ac483eed2b6c8516281eed1643627916eb134fdffbe96"

	timeBulletV3 = "- Time precision — all question categories: this rule takes precedence over the general required/prohibited-claim rules and category rubrics only for clock precision that is immaterial to answering the question. Determine the granularity needed to answer the question. If finer clock precision (minutes or seconds) is immaterial, do not mark the answer incorrect solely because it adds or omits that precision, even when that precision is explicitly listed in a required or prohibited claim. A required claim is satisfied if its only missing detail is such immaterial precision; a prohibited claim is not violated if its only match is such immaterial precision. This exception never excuses a missing separate required fact, an incorrect day or period, an incorrect requested order, interval, duration or count, a time-zone conversion that changes a relevant fact, or an incorrect answerability. Do not infer a known day from an unknown one. When finer timing is material to the question, require it to be correct and supported. All other required and prohibited claims remain binding."
)

func TestJ3InstructionsDifferFromV2OnlyInTheTimePrecisionBullet(t *testing.T) {
	v2 := mustReadBytes(t, "testdata/instructions-v2.txt")
	if string(ident.HashBytes(v2)) != v2PromptSetSHA {
		t.Fatal("the v2 fixture is not the v2 instructions")
	}
	lines := strings.Split(string(v2), "\n")
	n := 0
	for i, l := range lines {
		if strings.HasPrefix(l, "- Time precision") {
			lines[i] = timeBulletV3
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d Time precision bullets in v2", n)
	}
	if got := judge.Instructions(); got != strings.Join(lines, "\n") {
		t.Errorf("instructions.txt is not v2 with the v3 bullet:\n%s", got)
	}
	if strings.Count(judge.Instructions(), "Time precision") != 1 {
		t.Error("the bullet must appear once")
	}
}

func TestJ3OnlyThePromptSetMovesAndOldIdentitiesAreReproducible(t *testing.T) {
	id := judge.DefaultIdentity([]byte(`{"profile":"haiku"}`))
	if string(id.PromptSetSHA) == v2PromptSetSHA {
		t.Fatal("the prompt set is still v2")
	}
	if string(id.RubricSetSHA) != v2RubricSetSHA || string(judge.SyntheticCasesSHA()) != v2CasesSHA {
		t.Errorf("rubric %s or cases %s moved", id.RubricSetSHA, judge.SyntheticCasesSHA())
	}
	for name, p := range map[string][2]string{
		"input template": {string(id.InputTemplateSHA), "d779254ab245aaf6123406aea6f29ac4ae59fb4a61a8a2a7684e7ad78d8be4aa"},
		"schema":         {string(id.SchemaSHA), "1bcdb0355bee4285f4ac3fa267e9dbca02f33ef4b2e7da8f2fec959a5f8cb263"},
		"parser":         {string(id.ParserSHA), "2c73fda6130c89b9280f6c1a7c0185ed9670e179bd9da0e405b51a5c85ac4eb3"},
		"retry policy":   {string(id.RetryPolicySHA), "2a66398f301a0f97e8b5f887ad3650881b4d799917f5886c6f1dd30fd3cb5c10"},
	} {
		if p[0] != p[1] {
			t.Errorf("%s changed", name)
		}
	}
	v2 := id
	v2.PromptSetSHA = ident.SHA256(v2PromptSetSHA)
	if string(v2.ID()) != legacyV2CLIJudgeID {
		t.Errorf("the v2 judge id is not reproducible: %s", v2.ID())
	}
	w := newWorld(t, 2)
	w.id = v2
	if plan, _ := w.build(t); string(plan.JudgePlanID) != legacyV2CLIPlanID {
		t.Errorf("the v2 plan id is not reproducible: %s", plan.JudgePlanID)
	}
	v1 := v1Identity([]byte(`{"profile":"haiku"}`))
	if string(v1.ID()) != legacyV1CLIJudgeID || v1.ID() == v2.ID() || id.ID() == v2.ID() {
		t.Error("v1, v2 and v3 judge ids must be three different, reproducible ids")
	}
}
