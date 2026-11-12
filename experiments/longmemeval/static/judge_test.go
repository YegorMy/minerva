package static

import (
	"encoding/json"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	lme "aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/experiments/longmemeval/pilotrun"
	"aluna/minerva/runner"
	"aluna/minerva/runner/anthropic"
)

func TestJudgePreservesLMERubricsAndBlinding(t *testing.T) {
	for _, c := range []struct {
		kind, marker string
		abstain      bool
	}{
		{pilot.TypeSingleSessionUser, "subset", false},
		{pilot.TypeTemporalReasoning, "off-by-one", false},
		{pilot.TypeKnowledgeUpdate, "updated answer", false},
		{pilot.TypeSingleSessionPreference, "rubric", false},
		{pilot.TypeMultiSession, "unanswerable", true},
	} {
		t.Run(c.kind, func(t *testing.T) {
			task := arm.TaskKey{CaseID: "PRIVATE-CASE", Cell: "PRIVATE-CELL"}
			payload := `{"answer":"response","abstained":false,"citations":["c001"]}`
			if c.abstain {
				payload = `{"answer":"","abstained":true,"citations":[]}`
			}
			ref := Reference{Question: lme.QuestionRow{CaseID: task.CaseID, Question: "question"}, Label: lme.PrivateRow{CaseID: task.CaseID, QuestionType: c.kind, Abstention: c.abstain, Answer: json.RawMessage(`"gold"`)}}
			row := armdb.AnswerRecord{Task: task, Envelope: []byte(payload)}
			req, sha, err := judgeRequest(row, ref, []byte("synthetic-seed"))
			if err != nil || sha == "" {
				t.Fatal(err)
			}
			if _, err := anthropic.WireSchema(req.Schema); err != nil {
				t.Fatalf("real LME judge request is incompatible with Anthropic structured output: %v", err)
			}
			if !strings.Contains(strings.ToLower(req.Instructions), c.marker) {
				t.Fatalf("wrong rubric: %s", req.Instructions)
			}
			if strings.Contains(req.Input+req.TaskID, "PRIVATE-") || strings.Contains(req.Input, "c001") {
				t.Fatal("judge saw cell/source identifiers")
			}
			if c.abstain && !strings.Contains(req.Input, pilotrun.AbstainedHypothesis) {
				t.Fatal("empty abstention lost its meaning")
			}
			row.Task.Cell = "other-cell"
			other, _, _ := judgeRequest(row, ref, []byte("synthetic-seed"))
			if other.TaskID == req.TaskID {
				t.Fatal("two cells shared a judge task")
			}
			ref.Label.CaseID = "wrong-case"
			if _, _, err = judgeRequest(row, ref, nil); err == nil {
				t.Fatal("wrong gold joined")
			}
		})
	}
}

func TestNativeJudgeSchemaKeepsPilotV2VerdictParsing(t *testing.T) {
	schema, err := runner.CompileSchema(JudgeSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, verdict := range []string{"yes", "no", "Yes.", "No.", "maybe"} {
		raw, _ := json.Marshal(map[string]string{"verdict": verdict, "explanation": "synthetic"})
		payload, code, _ := schema.Validate(raw, pilotrun.JudgeV2MaxOutputBytes)
		env, ok := pilot.ParseJudgeEnvelope(payload)
		if code != "" || !ok || pilot.ParseVerdict(env.Verdict) != pilot.ParseVerdict(verdict) {
			t.Fatalf("schema changed verdict parsing for %q", verdict)
		}
	}
}
