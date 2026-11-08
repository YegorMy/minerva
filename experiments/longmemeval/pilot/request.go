package pilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
)

// RequestWrapperID names the LME request wrapper. The wrapper builds the frozen E1 request and
// prepends ONE framing block to Request.Input (same block, same delimiter bytes, for both
// models and for extraction and answering); Request.Instructions and the frozen prompt files
// are unchanged. The identity binds the actual bytes (settings, final request), not names, so
// an unframed (cost-only dev) record can never be mistaken for a framed one and old records or
// caches are not reusable.
const RequestWrapperID = "lme-request/1"

// Delimiters of the prepended framing block (exact bytes are part of the pinned wrapper).
const (
	FramingBegin = "<lme-framing>\n"
	FramingEnd   = "\n</lme-framing>\n"
)

// Stage of a model request.
type Stage string

// Request stages.
const (
	StageExtract Stage = "extract"
	StageAnswer  Stage = "answer"
	StageJudge   Stage = "judge" // Haiku subscription; dev telemetry only (no identity hash)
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
	ProfileID         string `json:"profile_id"`
	ProfileSHA256     string `json:"profile_sha256"` // actual public settings bytes behind ProfileID
	FinalRequestSHA   string `json:"final_request_fingerprint"`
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
	ProfileSHA256     string `json:"profile_sha256"`
	FinalRequestSHA   string `json:"final_request_fingerprint"` // Runner fingerprint: effective profile, settings, limits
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
		x.BaseRequestSHA256 == "" || x.ProfileID == "" || x.ProfileSHA256 == "" || x.FinalRequestSHA == "" ||
		x.PromptSHA256 == "" || x.SchemaSHA256 == "" {
		return "", errors.New("extract identity: incomplete")
	}
	if x.Representation != string(A) && x.Representation != string(B) {
		return "", errors.New("extract identity: representation must be A or B")
	}
	return hashJSON(x)
}

// Hash is the request identity hash; it fails on incomplete identities, including the cell.
func (x AnswerIdentity) Hash() (string, error) {
	if x.Stage != StageAnswer || x.WrapperID != RequestWrapperID || x.FramingID == "" || x.FramingSHA256 == "" ||
		x.BaseRequestSHA256 == "" || x.ProfileID == "" || x.ProfileSHA256 == "" || x.FinalRequestSHA == "" ||
		x.PromptSHA256 == "" || x.SchemaSHA256 == "" || x.PayloadSHA256 == "" || x.QuestionDate == "" {
		return "", errors.New("answer identity: incomplete")
	}
	if err := x.Cell.Key("x", 0).Validate(); err != nil {
		return "", err
	}
	return hashJSON(x)
}

// AnswerSettings are shared by all five cells and pinned before any pilot run. Every config
// pin is a sha256 of the actual settings bytes, not a name. Quality seen on pilot50 never
// changes them (pilot vs dev).
type AnswerSettings struct {
	TopK            int    `json:"top_k"`              // 50
	Rerank          bool   `json:"rerank"`             // true, one call over the dense top-K
	MaxPayloadBytes int    `json:"max_payload_bytes"`  // 8192 UTF-8 bytes: headers, metadata and separators included
	SelectionRule   string `json:"selection_rule"`     // SelectionRuleScorePack
	OrderingRule    string `json:"ordering_rule"`      // OrderingChronological
	UnitRenderSHA   string `json:"unit_render_sha256"` // exact bytes of the serialized unit incl. headers (spec text hash)
	EmbeddingID     string `json:"embedding_profile_id"`
	EmbeddingSHA    string `json:"embedding_config_sha256"`
	RerankerID      string `json:"reranker_profile_id"`
	RerankerSHA     string `json:"reranker_config_sha256"`
	ProjectionID    string `json:"projection_id"` // canonical projection version for raw units
	ProjectionSHA   string `json:"projection_sha256"`
	AnswerPromptSHA string `json:"answer_prompt_sha256"`
	AnswerSchemaSHA string `json:"answer_schema_sha256"`
	AnswererProfile string `json:"answerer_profile_id"` // gpt-6-luna high for every cell
}

// Pinned pilot answer settings.
const (
	PinnedTopK            = 50
	PinnedMaxPayloadBytes = 8192
	// SelectionRuleScorePack: serialize every candidate unit WITH its LME header and citation
	// metadata first, then run the E1 algorithm (rerank score order, whole units, skip an
	// oversized unit and continue) under the 8192-byte cap. It is not the byte-identical E1
	// selected set, because headers consume cap.
	SelectionRuleScorePack = "e1-score-pack-headers/1"
	// OrderingChronological: after selection only, the chosen units are permuted into
	// ascending (OrderAnchor, unit id) order with refs unchanged. No other fallback exists.
	OrderingChronological = "chronological/1"
)

// Validate checks the pinned values.
func (s AnswerSettings) Validate() error {
	if s.TopK != PinnedTopK || !s.Rerank || s.MaxPayloadBytes != PinnedMaxPayloadBytes {
		return errors.New("answer settings: top-k, rerank and payload cap must equal the pinned E1 values")
	}
	if s.SelectionRule != SelectionRuleScorePack || s.OrderingRule != OrderingChronological {
		return errors.New("answer settings: unknown selection or ordering rule")
	}
	for _, v := range []string{s.UnitRenderSHA, s.EmbeddingID, s.EmbeddingSHA, s.RerankerID, s.RerankerSHA, s.ProjectionID,
		s.ProjectionSHA, s.AnswerPromptSHA, s.AnswerSchemaSHA, s.AnswererProfile} {
		if v == "" {
			return errors.New("answer settings: missing profile or hash pin")
		}
	}
	return nil
}

// SourceTuple is one source of a unit: the session time (floating wall clock, minute
// precision), the session's haystack ordinal, the turn ordinal and the role. A raw unit has
// one or more; a derived A/B unit keeps ALL of its sources. Their dates are source dates, never
// the date of the described fact and never a valid_from.
type SourceTuple struct {
	SessionTime    string `json:"session_time"` // lme-time/1 normal form
	SessionOrdinal int    `json:"session_ordinal"`
	TurnOrdinal    int    `json:"turn_ordinal"`
	Role           string `json:"role"`
}

// Less orders tuples by (session time, session ordinal, turn ordinal).
func (a SourceTuple) Less(b SourceTuple) bool {
	if a.SessionTime != b.SessionTime {
		return a.SessionTime < b.SessionTime // fixed-width ISO form: lexical = chronological
	}
	if a.SessionOrdinal != b.SessionOrdinal {
		return a.SessionOrdinal < b.SessionOrdinal
	}
	return a.TurnOrdinal < b.TurnOrdinal
}

// SortSources returns the tuples in the deterministic header order (all are kept).
func SortSources(src []SourceTuple) []SourceTuple {
	out := append([]SourceTuple(nil), src...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out
}

// OrderAnchor is the unit's presentation-order key: its minimum source tuple.
func OrderAnchor(src []SourceTuple) (SourceTuple, error) {
	if len(src) == 0 {
		return SourceTuple{}, errors.New("unit without sources")
	}
	return SortSources(src)[0], nil
}

// UnitLess is the chronological presentation order: anchor, then stable unit id.
func UnitLess(aSrc []SourceTuple, aID string, bSrc []SourceTuple, bID string) (bool, error) {
	a, err := OrderAnchor(aSrc)
	if err != nil {
		return false, err
	}
	b, err := OrderAnchor(bSrc)
	if err != nil {
		return false, err
	}
	if a.Less(b) || b.Less(a) {
		return a.Less(b), nil
	}
	return aID < bID, nil
}
