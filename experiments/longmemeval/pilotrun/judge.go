package pilotrun

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

// Judge prompts. Semantics are ported from the official LongMemEval evaluate_qa.py
// get_anscheck_prompt (read as a reference; not downloaded or run). The five variants differ in
// the same way as the official ones: temporal questions tolerate off-by-one in days/weeks/months,
// knowledge-update accepts an updated answer next to old information, preference questions are
// judged against a rubric, abstention questions are correct iff the response identifies the
// question as unanswerable. The model is asked for a yes/no verdict; the instruction text below
// is hashed into JudgeSpec.PromptSetSHA256.
var judgePrompts = map[string]string{
	pilot.PromptDefault: `I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response is equivalent to the correct answer or contains all the intermediate steps to get the correct answer, you should also answer yes. If the response only contains a subset of the information required by the answer, answer no.
Reply with the verdict only, in the "verdict" field: yes or no.`,
	pilot.PromptTemporal: `I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response is equivalent to the correct answer or contains all the intermediate steps to get the correct answer, you should also answer yes. If the response only contains a subset of the information required by the answer, answer no. In addition, do not penalize off-by-one errors for the number of days. If the question asks for the number of days/weeks/months, etc., and the model makes off-by-one errors (e.g., predicting 19 days when the answer is 18), the model's response is still correct.
Reply with the verdict only, in the "verdict" field: yes or no.`,
	pilot.PromptUpdate: `I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response contains some previous information along with an updated answer, the response should be considered as correct as long as the updated answer is the required answer.
Reply with the verdict only, in the "verdict" field: yes or no.`,
	pilot.PromptPreference: `I will give you a question, a rubric for desired personalized response, and a response from a model. Please answer yes if the response satisfies the desired response. Otherwise, answer no. The model does not need to reflect all the points in the rubric. The response is correct as long as it recalls and utilizes the user's personal information correctly.
Reply with the verdict only, in the "verdict" field: yes or no.`,
	pilot.PromptAbstention: `I will give you an unanswerable question, an explanation, and a response from a model. Please answer yes if the model correctly identifies the question as unanswerable. The model could say that the information is incomplete, or some other information is given but the asked information is not.
Reply with the verdict only, in the "verdict" field: yes or no.`,
}

var judgePromptOrder = []string{pilot.PromptDefault, pilot.PromptTemporal, pilot.PromptUpdate, pilot.PromptPreference, pilot.PromptAbstention}

// JudgeSchema is the response schema of the judge. "verdict" is deliberately a free string so an
// off-protocol answer reaches ParseVerdict and is retained, not rejected by the runner.
var JudgeSchema = []byte(`{"type":"object","additionalProperties":false,"required":["verdict"],"properties":{"verdict":{"type":"string","maxLength":512}}}`)

// PromptSetSHA256 is the pinned hash of the five prompt texts (ids and bytes, fixed order).
func PromptSetSHA256() string {
	var b strings.Builder
	for _, id := range judgePromptOrder {
		b.WriteString(id + "\n" + judgePrompts[id] + "\n--\n")
	}
	return sha([]byte(b.String()))
}

// AbstainedHypothesis stands for an answer that abstained (its answer text is empty by schema).
const AbstainedHypothesis = "I do not have enough information in memory to answer this question."

// BlindID is an HMAC of the row key under a private seed (as in e1 evaluation/blind.go).
func BlindID(seed []byte, k pilot.CellKey) string {
	m := hmac.New(sha256.New, seed)
	m.Write([]byte("lme-blind/1\x00" + k.String()))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// JudgeInput renders the user text of a judge request from the blinded fields only.
func JudgeInput(r pilot.JudgeRequest) string {
	label := "Correct Answer"
	switch r.PromptID {
	case pilot.PromptPreference:
		label = "Rubric"
	case pilot.PromptAbstention:
		label = "Explanation"
	}
	tail := "Is the model response correct? Answer yes or no only."
	if r.PromptID == pilot.PromptAbstention {
		tail = "Does the model correctly identify the question as unanswerable? Answer yes or no only."
	}
	return fmt.Sprintf("Question: %s\n\n%s: %s\n\nModel Response: %s\n\n%s", r.Question, label, r.Gold, r.Hypothesis, tail)
}

// JudgeCallRequest builds the blinded runner request. The task id is the blind id; nothing else
// (case, cell, representation, extractor, replicate, model name) is present.
func JudgeCallRequest(r pilot.JudgeRequest) (runner.Request, string, error) {
	if err := r.Validate(); err != nil || r.Hypothesis == "" {
		return runner.Request{}, "", fmt.Errorf("judge request invalid: %v", err)
	}
	in := JudgeInput(r)
	req := runner.Request{TaskID: r.BlindID, Instructions: judgePrompts[r.PromptID], Input: in, Schema: JudgeSchema,
		Limits: runner.Limits{MaxInputBytes: max(runner.DefaultMaxInputBytes, len(in)+len(r.PromptID)+1), MaxOutputBytes: 4 << 10}}
	ident, err := artifact.HashArray("lme-judge-req/1", r.PromptID, artifact.SHA256Hex([]byte(req.Instructions)), artifact.SHA256Hex([]byte(in)), artifact.SHA256Hex(JudgeSchema))
	return req, ident, err
}

type verdictPayload struct {
	Verdict string `json:"verdict"`
}

func payloadVerdict(p json.RawMessage) (string, bool) {
	var v verdictPayload
	if json.Unmarshal(p, &v) != nil {
		return "", false
	}
	return v.Verdict, true
}

// JudgeAccept is the CallTask.Accept of a judge call: only a parsed yes/no ends the task.
func JudgeAccept(res runner.Result) bool {
	v, ok := payloadVerdict(res.Payload)
	return ok && pilot.ParseVerdict(v) != pilot.VerdictUnparsed
}

// JudgeRecordOf derives the durable pilot.JudgeRecord of a task from the replayed journal:
// every received response is kept with a per-attempt journal ref and no call is invented.
// A task with no terminal state (no attempt and no stop, or interrupted mid-way) has no record
// and counts as missing. limit is the manifest's pinned attempt limit.
func JudgeRecordOf(key pilot.CellKey, blind, promptID string, limit int, v *TaskView) (pilot.JudgeRecord, bool) {
	rec := pilot.JudgeRecord{Key: key, BlindID: blind, PromptID: promptID, AttemptLimit: limit}
	if v == nil {
		return rec, false
	}
	n := len(v.Attempts)
	if n > limit {
		n = limit
	}
	rec.Attempts = n
	for i := 0; i < n; i++ {
		a := v.Attempts[i]
		rec.AttemptRefs = append(rec.AttemptRefs, fmt.Sprintf("judge-journal:%s#%d", blind, a.N))
		if i < n-1 {
			s, _ := payloadVerdict(a.Payload)
			rec.EarlierResponses = append(rec.EarlierResponses, s)
		}
	}
	if n == 0 {
		if v.Stop == "" {
			return rec, false
		}
		rec.State, rec.StopReason = pilot.StateBudgetStopped, stopReason(v.Stop)
		return rec, true
	}
	last := v.Attempts[n-1]
	if !last.Finished {
		return rec, false
	}
	if last.Status != runner.StatusOK {
		rec.State, rec.Error = pilot.StateFailed, last.ErrorCode
		rec.StopReason = pilot.StopTransport
		if last.Status == runner.StatusUnknown {
			rec.State, rec.StopReason = pilot.StateUnknown, pilot.StopUnknown
		}
		return rec, true
	}
	raw, _ := payloadVerdict(last.Payload)
	rec.FinalReceived, rec.RawResponse = true, raw
	rec.Verdict = pilot.ParseVerdict(raw)
	switch {
	case rec.Verdict != pilot.VerdictUnparsed:
		rec.State = pilot.StateOk
	case n >= limit:
		rec.State = pilot.StateUnparsed
	case v.Stop != "":
		rec.State, rec.StopReason, rec.Verdict = pilot.StateBudgetStopped, stopReason(v.Stop), ""
	default:
		return rec, false
	}
	return rec, true
}

func stopReason(s string) string {
	if s == StopReasonCallCap {
		return pilot.StopCallCap
	}
	return pilot.StopBudget
}
