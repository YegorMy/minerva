package pilot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	if dec.More() {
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

// JudgeRecord is the durable judgment of one answer row. RawResponse is retained verbatim so
// the verdict can be re-derived; State is a RowState (failed/unknown/unrun are explicit).
type JudgeRecord struct {
	Key         CellKey  `json:"key"`
	State       RowState `json:"state"`
	BlindID     string   `json:"blind_id"`
	PromptID    string   `json:"prompt_id"`
	Verdict     Verdict  `json:"verdict,omitempty"`
	RawResponse string   `json:"raw_response,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// Validate checks the state/verdict coupling.
func (j JudgeRecord) Validate() error {
	if err := j.Key.Validate(); err != nil {
		return err
	}
	if !j.State.Valid() || j.State == StateMissing {
		return fmt.Errorf("judge record %s: invalid state %q", j.Key, j.State)
	}
	if j.State == StateOk && (j.Verdict == "" || j.RawResponse == "") {
		return fmt.Errorf("judge record %s: ok needs a verdict and the raw response", j.Key)
	}
	if j.State != StateOk && j.Verdict != "" {
		return fmt.Errorf("judge record %s: only ok rows carry a verdict", j.Key)
	}
	return nil
}
