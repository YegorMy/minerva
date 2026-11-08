package pilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// RequestWrapperID names the LME request wrapper. The wrapper sits between the pinned lme
// artifacts and the frozen E1 request builders: it adds the lme-framing/1 text as a fixed,
// separately delimited block of the request and changes no byte of the frozen E1 prompt
// files, schemas or input formats. Both the base E1 request hash and the framing hash are
// part of the request identity, so an unframed (cost-only dev) record can never be mistaken
// for a framed one and old cost-only records/caches are not reusable.
const RequestWrapperID = "lme-request/1"

// Stage of a model request.
type Stage string

// Request stages.
const (
	StageExtract Stage = "extract"
	StageAnswer  Stage = "answer"
)

// ExtractIdentity is the identity of an extraction request. By construction it has no
// question or question_date field: extraction is question-independent and anchors relative
// dates on the session timestamp (carried by the e1-export part time).
type ExtractIdentity struct {
	Stage             Stage  `json:"stage"` // StageExtract
	WrapperID         string `json:"wrapper_id"`
	FramingID         string `json:"framing_id"`
	FramingSHA256     string `json:"framing_sha256"`
	BaseRequestSHA256 string `json:"base_request_sha256"` // the unchanged frozen E1 extract request
	ProfileID         string `json:"profile_id"`          // extractor model profile
	PromptSHA256      string `json:"prompt_sha256"`
	SchemaSHA256      string `json:"schema_sha256"`
	Representation    string `json:"representation"` // "A" or "B"
}

// AnswerIdentity is the identity of an answer request. QuestionDate is the original
// "YYYY/MM/DD (Dow) HH:MM" string; it is the only place the question date enters a model
// request ("now" for the answerer), never extraction.
type AnswerIdentity struct {
	Stage             Stage  `json:"stage"` // StageAnswer
	WrapperID         string `json:"wrapper_id"`
	FramingID         string `json:"framing_id"`
	FramingSHA256     string `json:"framing_sha256"`
	BaseRequestSHA256 string `json:"base_request_sha256"` // frozen E1 answer request incl. packed payload
	ProfileID         string `json:"profile_id"`
	PromptSHA256      string `json:"prompt_sha256"`
	SchemaSHA256      string `json:"schema_sha256"`
	PayloadSHA256     string `json:"payload_sha256"` // chronologically rendered, capped memory payload
	QuestionDate      string `json:"question_date"`
	Cell              Cell   `json:"cell"`
}

func hashJSON(v any) (string, error) {
	b, err := json.Marshal(v) // struct field order is fixed, so the encoding is canonical
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// Hash is the request identity hash; it fails on incomplete identities.
func (x ExtractIdentity) Hash() (string, error) {
	if x.Stage != StageExtract || x.WrapperID != RequestWrapperID || x.FramingID == "" || x.FramingSHA256 == "" ||
		x.BaseRequestSHA256 == "" || x.ProfileID == "" || x.PromptSHA256 == "" || x.SchemaSHA256 == "" {
		return "", errors.New("extract identity: incomplete")
	}
	if x.Representation != string(A) && x.Representation != string(B) {
		return "", errors.New("extract identity: representation must be A or B")
	}
	return hashJSON(x)
}

// Hash is the request identity hash; it fails on incomplete identities.
func (x AnswerIdentity) Hash() (string, error) {
	if x.Stage != StageAnswer || x.WrapperID != RequestWrapperID || x.FramingID == "" || x.FramingSHA256 == "" ||
		x.BaseRequestSHA256 == "" || x.ProfileID == "" || x.PromptSHA256 == "" || x.SchemaSHA256 == "" ||
		x.PayloadSHA256 == "" || x.QuestionDate == "" {
		return "", errors.New("answer identity: incomplete")
	}
	return hashJSON(x)
}

// AnswerSettings are shared by all five cells and pinned before any pilot run. They are the
// E1 values (harness.MaxMemoryBytes, dense top-50 + one rerank call, MaxPairs 50) plus the
// LME-specific ordering rule. Quality seen on pilot50 never changes them (pilot vs dev).
type AnswerSettings struct {
	TopK            int    `json:"top_k"`             // 50
	Rerank          bool   `json:"rerank"`            // true, one call over the dense top-K
	MaxPayloadBytes int    `json:"max_payload_bytes"` // 8192 UTF-8 bytes, whole memory payload
	SelectionRule   string `json:"selection_rule"`    // "e1-pack/1": rerank order, whole units, skip oversized
	OrderingRule    string `json:"ordering_rule"`     // "chronological/1": see PILOT-DESIGN.md section 3
	EmbeddingID     string `json:"embedding_profile_id"`
	RerankerID      string `json:"reranker_profile_id"`
	AnswerPromptSHA string `json:"answer_prompt_sha256"`
	AnswerSchemaSHA string `json:"answer_schema_sha256"`
	AnswererProfile string `json:"answerer_profile_id"` // gpt-6-luna high for every cell
}

// Pinned pilot answer settings.
const (
	PinnedTopK            = 50
	PinnedMaxPayloadBytes = 8192
	SelectionRuleE1Pack   = "e1-pack/1"
	OrderingChronological = "chronological/1"
)

// Validate checks the pinned values.
func (s AnswerSettings) Validate() error {
	if s.TopK != PinnedTopK || !s.Rerank || s.MaxPayloadBytes != PinnedMaxPayloadBytes {
		return errors.New("answer settings: top-k, rerank and payload cap must equal the pinned E1 values")
	}
	if s.SelectionRule != SelectionRuleE1Pack || s.OrderingRule != OrderingChronological {
		return errors.New("answer settings: unknown selection or ordering rule")
	}
	if s.EmbeddingID == "" || s.RerankerID == "" || s.AnswerPromptSHA == "" || s.AnswerSchemaSHA == "" || s.AnswererProfile == "" {
		return errors.New("answer settings: missing profile or hash pin")
	}
	return nil
}
