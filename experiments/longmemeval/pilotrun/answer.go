package pilotrun

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// RetrievalRecord is the durable result of per-case retrieval for one cell: the exact packed
// payload plus diagnostics. It holds no gold and no label.
type RetrievalRecord struct {
	Key           pilot.CellKey       `json:"key"`
	Identity      string              `json:"identity"`
	UnitRenderSHA string              `json:"unit_render_sha256"`
	Candidates    int                 `json:"candidate_units"` // units in the case scope before top-k
	Payload       string              `json:"payload"`
	PayloadSHA256 string              `json:"payload_sha256"`
	PayloadBytes  int                 `json:"payload_bytes"`
	PackedUnits   int                 `json:"packed_units"`
	Refs          []model.SpanRef     `json:"citation_refs"`
	Tuples        []pilot.SourceTuple `json:"source_tuples"` // all source tuples of packed units (evaluator-only join key)
	OversizedIDs  []string            `json:"oversized_ids,omitempty"`
	DroppedIDs    []string            `json:"budget_dropped_ids,omitempty"`
	ElapsedMS     int64               `json:"elapsed_ms"`
}

// Answer is the accepted answer envelope.
type Answer struct {
	Answer    string          `json:"answer"`
	Abstained bool            `json:"abstained"`
	Citations []model.SpanRef `json:"citations"`
}

// ValidateAnswer applies the frozen E1 answer protocol to a payload against the packed
// allowlist: schema, abstention shape, non-empty citations from the supplied refs, no duplicates.
// Any failure is a protocol error (retried), never a repaired or auto-abstained answer.
func ValidateAnswer(payload []byte, allow map[model.SpanRef]bool) (Answer, error) {
	var out Answer
	_, schema := harness.AnswerProtocol()
	cs, err := runner.CompileSchema(schema)
	if err != nil {
		return out, err
	}
	raw, code, _ := cs.Validate(payload, harness.MaxAnswerBytes)
	if code != "" || json.Unmarshal(raw, &out) != nil {
		return Answer{}, fmt.Errorf("answer: schema violation")
	}
	if out.Abstained {
		if out.Answer != "" || len(out.Citations) != 0 {
			return Answer{}, fmt.Errorf("answer: abstention carries content")
		}
		return out, nil
	}
	if strings.TrimSpace(out.Answer) == "" || len(out.Citations) == 0 {
		return Answer{}, fmt.Errorf("answer: empty answer or citations")
	}
	seen := map[model.SpanRef]bool{}
	for _, c := range out.Citations {
		k := refKey(c)
		if c.ValidateShape() != nil || !allow[k] {
			return Answer{}, fmt.Errorf("answer: citation outside the supplied memory")
		}
		if seen[k] {
			return Answer{}, fmt.Errorf("answer: duplicate citation")
		}
		seen[k] = true
	}
	return out, nil
}

// AnswerTaskID is the stable task id of one answer row.
func AnswerTaskID(runID string, k pilot.CellKey) (string, error) {
	return artifact.HashArray("lme-answer-task/1", runID, k.String())
}

// AnswerCall builds the answer CallTask of a cell row from its retrieval record. The identity
// binds framing, profile, settings, final runner fingerprint, prompt, schema, payload,
// question date and cell (pilot.AnswerIdentity).
func AnswerCall(runID string, q longmemeval.QuestionRow, rr RetrievalRecord, profileID, profileSHA string, prof runner.Profile, maxAttempts int, sub bool) (CallTask, error) {
	instr, schema := harness.AnswerProtocol()
	in, err := AnswerInput(q.Question, q.QuestionDate, []byte(rr.Payload))
	if err != nil {
		return CallTask{}, err
	}
	maxOut := harness.AnswerMaxOutputTokens
	if sub {
		maxOut = 0
	}
	req := runner.Request{Instructions: instr, Input: in, Schema: bytes.Clone(schema),
		Limits: runner.Limits{MaxInputBytes: max(runner.DefaultMaxInputBytes, len(in)+1), MaxOutputBytes: harness.MaxAnswerBytes, MaxOutputTokens: maxOut}}
	id, err := AnswerTaskID(runID, rr.Key)
	if err != nil {
		return CallTask{}, err
	}
	req.TaskID, req.AttemptID = id, "identity"
	fp, err := runner.Fingerprint(req, prof)
	if err != nil {
		return CallTask{}, err
	}
	base, _ := artifact.HashArray("lme-answer-base/1", sha([]byte(instr)), sha(schema), sha([]byte(in)))
	ident, err := pilot.AnswerIdentity{Stage: pilot.StageAnswer, WrapperID: pilot.RequestWrapperID, FramingID: longmemeval.FramingID,
		FramingSHA256: longmemeval.FramingSHA256(), BaseRequestSHA256: base, ProfileID: profileID, ProfileSHA256: profileSHA, FinalRequestSHA: fp,
		PromptSHA256: sha([]byte(instr)), SchemaSHA256: sha(schema), PayloadSHA256: rr.PayloadSHA256, QuestionDate: q.QuestionDate.Original,
		Cell: pilot.Cell{Representation: rr.Key.Representation, ExtractorProfile: rr.Key.ExtractorProfile}}.Hash()
	if err != nil {
		return CallTask{}, err
	}
	allow := map[model.SpanRef]bool{}
	for _, r := range rr.Refs {
		allow[refKey(r)] = true
	}
	return CallTask{ID: id, Identity: ident, Req: req, MaxAttempts: maxAttempts, RetryNonOK: true,
		Accept: func(res runner.Result) bool { _, err := ValidateAnswer(res.Payload, allow); return err == nil }}, nil
}

// AnswerRow is the state of one expected answer row, derived from the journal.
type AnswerRow struct {
	Key       pilot.CellKey  `json:"key"`
	State     pilot.RowState `json:"state"`
	Attempts  int            `json:"attempts"`
	Answer    *Answer        `json:"answer,omitempty"`
	ElapsedMS int64          `json:"elapsed_ms"` // sum over attempts
	InTokens  int64          `json:"input_tokens"`
	OutTokens int64          `json:"output_tokens"`
	Protocol  int            `json:"protocol_errors"` // ok results that failed the answer protocol
}

// AnswerRowOf derives the row state: ok (accepted), failed, unknown, budget_stopped (stop
// recorded), unrun (nothing). allow is the packed allowlist used to re-validate the accepted
// payload on read.
func AnswerRowOf(k pilot.CellKey, v *TaskView, allow map[model.SpanRef]bool, maxAttempts int) AnswerRow {
	r := AnswerRow{Key: k, State: pilot.StateUnrun}
	if v == nil {
		return r
	}
	r.Attempts = len(v.Attempts)
	for _, a := range v.Attempts {
		r.ElapsedMS += a.ElapsedMS
		if a.In != nil {
			r.InTokens += *a.In
		}
		if a.Out != nil {
			r.OutTokens += *a.Out
		}
		if a.Status == runner.StatusOK && !a.Accepted {
			r.Protocol++
		}
		if a.Accepted {
			if ans, err := ValidateAnswer(a.Payload, allow); err == nil {
				r.State, r.Answer = pilot.StateOk, &ans
				return r
			}
		}
	}
	switch {
	case v.Stop != "":
		r.State = pilot.StateBudgetStopped
	case r.Attempts == 0:
	default:
		last := v.Attempts[len(v.Attempts)-1]
		switch {
		case !last.Finished, last.Status == runner.StatusUnknown:
			// A dispatched attempt without a recorded outcome may have cost money: never unrun.
			r.State = pilot.StateUnknown
		default:
			r.State = pilot.StateFailed
		}
	}
	return r
}

// Hypothesis is the text the judge sees for an accepted answer.
func (r AnswerRow) Hypothesis() string {
	if r.Answer == nil {
		return ""
	}
	if r.Answer.Abstained {
		return AbstainedHypothesis
	}
	return r.Answer.Answer
}

// AllowFromRecord is the citation allowlist of a retrieval record.
func AllowFromRecord(rr *RetrievalRecord) map[model.SpanRef]bool {
	m := map[model.SpanRef]bool{}
	for _, r := range rr.Refs {
		m[refKey(r)] = true
	}
	return m
}
