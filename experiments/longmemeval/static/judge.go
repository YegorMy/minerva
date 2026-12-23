// Package static runs the LME static cells on the shared Arm executor.
package static

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/judgespec"
	"github.com/YegorMy/minerva/runner"
)

// Reference stays on the evaluator side; RunCell does not take it.
type Reference struct {
	Question lme.QuestionRow
	Label    lme.PrivateRow
}

// JudgeRow retains every planned parent. Request is nil unless its outcome is final.
// All rows count in the accuracy denominator; a missing request contributes zero to
// correct answers, with its outcome reported separately (not a semantic judge verdict).
type JudgeRow struct {
	Parent     armdb.ParentSpec
	Outcome    string // "unrun" when the parent has not been finalized
	Request    *runner.Request
	RequestSHA string
}

// JudgeSchema matches the v2 prompt's two string fields while remaining expressible
// as an Anthropic structured output. Verdict stays free text for the protocol parser.
var JudgeSchema = []byte(`{"type":"object","additionalProperties":false,"required":["verdict"],"properties":{"explanation":{"type":"string"},"verdict":{"type":"string","maxLength":512}}}`)

// PrepareJudges joins finalized answers to the scheduled parents, then builds the
// existing LME judge requests. db may be read-only. The same seed keeps blind IDs stable
// across resume; no case/cell labels or citations enter the judge request.
func PrepareJudges(db *rundb.DB, scope string, planned []armdb.ParentSpec, refs map[string]Reference, seed []byte) ([]JudgeRow, error) {
	records, err := armdb.Export(db, scope)
	if err != nil {
		return nil, err
	}
	finalized := make(map[arm.TaskKey]armdb.AnswerRecord, len(records))
	for _, r := range records {
		finalized[r.Task] = r
	}
	out := make([]JudgeRow, 0, len(planned))
	seen := map[arm.TaskKey]bool{}
	for _, p := range planned {
		if seen[p.Task] {
			return nil, fmt.Errorf("LME judge: duplicate scheduled parent")
		}
		seen[p.Task] = true
		row := JudgeRow{Parent: p, Outcome: "unrun"}
		if r, ok := finalized[p.Task]; ok {
			if r.QID != p.QID {
				return nil, fmt.Errorf("LME judge: parent question differs")
			}
			row.Outcome = string(r.Outcome)
			if r.Outcome == arm.OutcomeFinal {
				req, sha, err := judgeRequest(r, refs[p.Task.CaseID], seed)
				if err != nil {
					return nil, err
				}
				row.Request, row.RequestSHA = &req, sha
			}
			delete(finalized, p.Task)
		}
		out = append(out, row)
	}
	if len(finalized) != 0 {
		return nil, fmt.Errorf("LME judge: finalized parent outside scheduled set")
	}
	return out, nil
}

func judgeRequest(r armdb.AnswerRecord, ref Reference, seed []byte) (runner.Request, string, error) {
	if ref.Question.CaseID != r.Task.CaseID || ref.Label.CaseID != r.Task.CaseID {
		return runner.Request{}, "", fmt.Errorf("LME judge: case/reference mismatch")
	}
	o, perr := answer.ParseOutput(r.Envelope)
	if perr != nil {
		return runner.Request{}, "", perr
	}
	prompt, err := judgespec.JudgePromptID(ref.Label.QuestionType, ref.Label.Abstention)
	if err != nil {
		return runner.Request{}, "", err
	}
	gold, err := judgespec.FormatGold(ref.Label.Answer)
	if err != nil {
		return runner.Request{}, "", err
	}
	hypothesis := o.Answer
	if o.Abstained {
		hypothesis = judgespec.AbstainedHypothesis
	}
	key, _ := json.Marshal(r.Task)
	h := hmac.New(sha256.New, seed)
	h.Write([]byte("lme-arm-judge/1\n"))
	h.Write(key)
	req, _, err := judgespec.JudgeCallRequestV2(judgespec.JudgeRequest{BlindID: hex.EncodeToString(h.Sum(nil))[:32], PromptID: prompt, Question: ref.Question.Question, Gold: gold, Hypothesis: hypothesis})
	if err != nil {
		return req, "", err
	}
	req.Schema = JudgeSchema
	sha, err := ident.HashArray("lme-judge-req/3", prompt, req.Instructions, req.Input, string(req.Schema))
	return req, string(sha), err
}
