package pilot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// JudgeLabel is the only permitted description of a pilot score. It is never the official
// LongMemEval score (the official judge is gpt-4o via evaluate_qa.py; it is not run).
const JudgeLabel = "haiku-judged"

// LongMemEval question types (private-map values). The type decides the judge prompt.
const (
	TypeSingleSessionUser       = "single-session-user"
	TypeSingleSessionAssistant  = "single-session-assistant"
	TypeSingleSessionPreference = "single-session-preference"
	TypeMultiSession            = "multi-session"
	TypeTemporalReasoning       = "temporal-reasoning"
	TypeKnowledgeUpdate         = "knowledge-update"
)

// Judge prompt ids. Semantics are ported from the official evaluate_qa.py get_anscheck_prompt
// (read, not downloaded or executed here); the exact texts and their sha256 are pinned in the
// manifest via JudgeSpec.PromptSetSHA256.
const (
	PromptDefault    = "qa-default"    // single-session-user/assistant, multi-session
	PromptTemporal   = "qa-temporal"   // temporal-reasoning: off-by-one day/week/month tolerated
	PromptUpdate     = "qa-update"     // knowledge-update: updated answer counts, old info allowed
	PromptPreference = "qa-preference" // single-session-preference: rubric, not exact match
	PromptAbstention = "qa-abstention" // _abs: correct iff the answer says the info is unavailable
)

// JudgePromptID maps a private-map (type, abstention) to the prompt id. Only the evaluator
// side calls it; abstention comes from the private map, never from the case id.
func JudgePromptID(questionType string, abstention bool) (string, error) {
	if abstention {
		return PromptAbstention, nil
	}
	switch questionType {
	case TypeSingleSessionUser, TypeSingleSessionAssistant, TypeMultiSession:
		return PromptDefault, nil
	case TypeTemporalReasoning:
		return PromptTemporal, nil
	case TypeKnowledgeUpdate:
		return PromptUpdate, nil
	case TypeSingleSessionPreference:
		return PromptPreference, nil
	}
	return "", fmt.Errorf("judge: unknown question type %q", questionType)
}

// GoldFormatID names the FormatGold rule.
const GoldFormatID = "lme-gold-format/1"

// FormatGold renders the typed gold answer (raw JSON scalar of PrivateRow) for the judge.
// A string is used verbatim (no quotes, no trimming). A number is rendered as its original
// JSON literal text (no float round trip: "3" stays "3", "2.50" stays "2.50"). Anything else
// (null, bool, array, object) is an error.
func FormatGold(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("gold: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF { // the document must end here: rejects `3]`, `"x"}`, `1 2`
		return "", errors.New("gold: trailing data")
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return "", errors.New("gold: empty string")
		}
		return x, nil
	case json.Number:
		return x.String(), nil
	}
	return "", errors.New("gold: must be a JSON string or number")
}

// JudgeRequest is everything the judge sees. It deliberately has no case id, cell,
// representation, extractor, replicate or model field: only an opaque blind id (an HMAC held
// by the evaluator, as in e1 evaluation/blind.go) plus the content the prompt needs.
type JudgeRequest struct {
	BlindID    string `json:"blind_id"`
	PromptID   string `json:"prompt_id"`
	Question   string `json:"question"`
	Gold       string `json:"gold"` // FormatGold output
	Hypothesis string `json:"hypothesis"`
}

// Validate checks the trivial invariants.
func (r JudgeRequest) Validate() error {
	if r.BlindID == "" || r.Question == "" || r.Gold == "" {
		return errors.New("judge request: blind id, question and gold are required")
	}
	switch r.PromptID {
	case PromptDefault, PromptTemporal, PromptUpdate, PromptPreference, PromptAbstention:
	default:
		return fmt.Errorf("judge request: unknown prompt id %q", r.PromptID)
	}
	return nil
}

// Verdict is the parsed judge outcome.
type Verdict string

// Verdicts. Unparsed is never silently counted as "no".
const (
	VerdictYes      Verdict = "yes"
	VerdictNo       Verdict = "no"
	VerdictUnparsed Verdict = "unparsed"
)

// JudgeParserID names the ParseVerdict rule.
const JudgeParserID = "lme-judge-parse/1"

// ParseVerdict implements the pinned strict parser: the first whitespace token, lowercased and
// stripped of surrounding punctuation, must be exactly "yes" or "no".
func ParseVerdict(raw string) Verdict {
	f := strings.Fields(strings.ToLower(raw))
	if len(f) == 0 {
		return VerdictUnparsed
	}
	switch strings.Trim(f[0], ".,!\"'`*") {
	case "yes":
		return VerdictYes
	case "no":
		return VerdictNo
	}
	return VerdictUnparsed
}

// Terminal stop reasons of a judge task that did not run to a parsed verdict or to the pinned
// attempt limit. A stop never invents a call and never discards a response already received.
const (
	StopCallCap   = "call_cap"        // the stage call cap (JudgeSpec.MaxCalls) denied the next attempt
	StopBudget    = "budget_stop"     // a stage stop fired before the next attempt
	StopTransport = "transport"       // the last attempt produced no response (see Error)
	StopUnknown   = "unknown_outcome" // the last attempt's outcome is unknown (e.g. crash mid-call)
)

// JudgeRecord is the durable judgment of one answer row. The verdict is DERIVED: it must equal
// ParseVerdict of the retained final response, so the score can always be recomputed from the
// stored text.
//
// Policy. AttemptLimit is the effective pinned limit (JudgeSpec.MaxAttempts, 1..JudgeMaxAttempts).
// Only an unparsable response is retried; a parsed yes/no never is. Attempts is the number of
// calls actually made. Every attempt before the last is a received, unparsable response
// (EarlierResponses); the last attempt either has a received response (FinalReceived, text in
// RawResponse; an empty received response differs from no response) or none (transport
// failure / unknown outcome). AttemptRefs holds one durable journal reference per attempt made.
//
//   - ok: a parsed final response, no stop reason.
//   - unparsed: unparsable final response and either Attempts == AttemptLimit with no stop
//     reason, or Attempts < AttemptLimit with a recorded StopReason (cap/budget stop). Present,
//     counts 0 in correct/all-scheduled, never turned into "no".
//   - budget_stopped: the next attempt was denied (StopCallCap or StopBudget) with Attempts <
//     AttemptLimit; all received responses are kept (Attempts may be 0).
//   - failed / unknown: the last attempt has no received response; earlier responses are kept.
//   - unrun: no attempt.
type JudgeRecord struct {
	Key              CellKey  `json:"key"`
	State            RowState `json:"state"`
	BlindID          string   `json:"blind_id"`
	PromptID         string   `json:"prompt_id"`
	AttemptLimit     int      `json:"attempt_limit"`               // pinned effective limit
	Attempts         int      `json:"attempts"`                    // calls actually made
	AttemptRefs      []string `json:"attempt_refs,omitempty"`      // journal ref per attempt, len == Attempts
	EarlierResponses []string `json:"earlier_responses,omitempty"` // unparsable responses of attempts 1..n-1
	FinalReceived    bool     `json:"final_received,omitempty"`    // attempt n returned a response
	RawResponse      string   `json:"raw_response,omitempty"`      // verbatim response of attempt n
	StopReason       string   `json:"stop_reason,omitempty"`
	Verdict          Verdict  `json:"verdict,omitempty"`
	Error            string   `json:"error,omitempty"`
}

func validStop(s string) bool {
	return s == StopCallCap || s == StopBudget || s == StopTransport || s == StopUnknown
}

// Validate checks identity, state, history retention and the verdict/response coupling.
func (j JudgeRecord) Validate() error {
	if err := j.Key.Validate(); err != nil {
		return err
	}
	if j.BlindID == "" {
		return fmt.Errorf("judge record %s: empty blind id", j.Key)
	}
	if err := (JudgeRequest{BlindID: j.BlindID, PromptID: j.PromptID, Question: "q", Gold: "g"}).Validate(); err != nil {
		return fmt.Errorf("judge record %s: %w", j.Key, err)
	}
	if j.AttemptLimit < 1 || j.AttemptLimit > JudgeMaxAttempts {
		return fmt.Errorf("judge record %s: attempt limit %d out of range", j.Key, j.AttemptLimit)
	}
	if j.Attempts < 0 || j.Attempts > j.AttemptLimit {
		return fmt.Errorf("judge record %s: attempts %d out of range", j.Key, j.Attempts)
	}
	if j.StopReason != "" && !validStop(j.StopReason) {
		return fmt.Errorf("judge record %s: unknown stop reason %q", j.Key, j.StopReason)
	}
	if len(j.AttemptRefs) != j.Attempts {
		return fmt.Errorf("judge record %s: need one journal ref per attempt", j.Key)
	}
	for _, r := range j.AttemptRefs {
		if r == "" {
			return fmt.Errorf("judge record %s: empty journal ref", j.Key)
		}
	}
	if j.Attempts == 0 {
		if len(j.EarlierResponses) != 0 || j.FinalReceived || j.RawResponse != "" {
			return fmt.Errorf("judge record %s: a response without an attempt", j.Key)
		}
	} else {
		if len(j.EarlierResponses) != j.Attempts-1 {
			return fmt.Errorf("judge record %s: earlier responses must match attempts", j.Key)
		}
		for _, r := range j.EarlierResponses {
			if ParseVerdict(r) != VerdictUnparsed {
				return fmt.Errorf("judge record %s: a parsed response was retried", j.Key)
			}
		}
		if !j.FinalReceived && j.RawResponse != "" {
			return fmt.Errorf("judge record %s: response text without a received final attempt", j.Key)
		}
	}
	got := ParseVerdict(j.RawResponse)
	if j.Verdict != "" && (!j.FinalReceived || j.Verdict != got) {
		return fmt.Errorf("judge record %s: verdict %q does not match the raw response", j.Key, j.Verdict)
	}
	switch j.State {
	case StateOk:
		if !j.FinalReceived || got == VerdictUnparsed || j.Verdict != got || j.StopReason != "" {
			return fmt.Errorf("judge record %s: ok needs a parsed final response and no stop", j.Key)
		}
	case StateUnparsed:
		if !j.FinalReceived || got != VerdictUnparsed || j.Verdict != VerdictUnparsed {
			return fmt.Errorf("judge record %s: unparsed needs an unparsable final response", j.Key)
		}
		if j.StopReason != "" && j.StopReason != StopCallCap && j.StopReason != StopBudget {
			return fmt.Errorf("judge record %s: a received unparsable response can only be stopped by call_cap or budget_stop", j.Key)
		}
		if exhausted := j.Attempts == j.AttemptLimit; exhausted == (j.StopReason != "") {
			return fmt.Errorf("judge record %s: unparsed needs exactly the attempt limit %d, or a recorded stop reason", j.Key, j.AttemptLimit)
		}
	case StateBudgetStopped:
		if j.StopReason != StopCallCap && j.StopReason != StopBudget {
			return fmt.Errorf("judge record %s: budget_stopped needs a call_cap or budget_stop reason", j.Key)
		}
		if j.Attempts >= j.AttemptLimit || j.Verdict != "" || (j.Attempts > 0 && (!j.FinalReceived || got != VerdictUnparsed)) {
			return fmt.Errorf("judge record %s: budget_stopped keeps received unparsable responses, never overrides a parsed one, and stops before the limit", j.Key)
		}
	case StateFailed, StateUnknown:
		if j.Attempts < 1 || j.FinalReceived || j.Verdict != "" {
			return fmt.Errorf("judge record %s: %s needs a last attempt without a response and no verdict", j.Key, j.State)
		}
	case StateUnrun:
		if j.Attempts != 0 || j.Verdict != "" {
			return fmt.Errorf("judge record %s: unrun has no attempt", j.Key)
		}
	default:
		return fmt.Errorf("judge record %s: invalid state %q", j.Key, j.State)
	}
	return nil
}

// JudgeTally are the headline counts of a judgment set, computed over the exact expected keys.
type JudgeTally struct {
	Scheduled int `json:"scheduled"`
	Correct   int `json:"correct"` // verdict yes
	Parsed    int `json:"parsed"`  // yes or no
	Unparsed  int `json:"unparsed"`
	Failed    int `json:"failed"`
	Unknown   int `json:"unknown"`
	Unrun     int `json:"unrun"`
	Stopped   int `json:"budget_stopped"`
	Missing   int `json:"missing"`
}

// CorrectOverScheduled is the pipeline-level metric: unparsed and every non-ok row count as 0.
func (t JudgeTally) CorrectOverScheduled() float64 {
	if t.Scheduled == 0 {
		return 0
	}
	return float64(t.Correct) / float64(t.Scheduled)
}

// CorrectOverParsed is reported separately; ok is false when nothing was parsed.
func (t JudgeTally) CorrectOverParsed() (float64, bool) {
	if t.Parsed == 0 {
		return 0, false
	}
	return float64(t.Correct) / float64(t.Parsed), true
}

// Tally validates every record, checks exact completeness against expected (duplicates and
// foreign keys refused) and counts the states.
func Tally(expected []CellKey, recs []JudgeRecord) (JudgeTally, error) {
	rows := make([]Row, len(recs))
	for i, r := range recs {
		if err := r.Validate(); err != nil {
			return JudgeTally{}, err
		}
		rows[i] = Row{Key: r.Key, State: r.State}
	}
	c, err := CheckCompleteness(expected, rows)
	if err != nil {
		return JudgeTally{}, err
	}
	t := JudgeTally{Scheduled: c.Expected, Unparsed: c.ByState[StateUnparsed], Failed: c.ByState[StateFailed],
		Unknown: c.ByState[StateUnknown], Unrun: c.ByState[StateUnrun], Stopped: c.ByState[StateBudgetStopped],
		Missing: c.ByState[StateMissing]}
	for _, r := range recs {
		if r.State == StateOk {
			t.Parsed++
			if r.Verdict == VerdictYes {
				t.Correct++
			}
		}
	}
	return t, nil
}
