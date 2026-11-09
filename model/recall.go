package model

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Recall types (RFC-014 §9) for recall over current canonical beliefs. Coverage and limits
// reuse the evidence search types of index.go.
//
// The budget unit is utf8-bytes@1 (AppliedLimits.Tokenizer) over the serialized emitted
// items, metadata included, not over Statement alone. Several queries share one output budget.

// Recall limits.
const (
	DefaultRecallItems  = 20
	DefaultRecallTokens = 8192
	MaxRecallItems      = 100
	MaxRecallTokens     = 65536
	MaxRecallQueries    = 8
	MaxRecallQueryBytes = 2 << 10
)

// RecallBudgetUnit is the unit of MaxTokens and AppliedLimits for recall.
const RecallBudgetUnit = "utf8-bytes@1"

// RecallKindBelief is the only recall kind supported in v1.
const RecallKindBelief = "belief"

// RecallRequest asks for memory items. v1 supports the global route, mode current and
// kind belief only, over belief index generations. Strategies: auto-v1, dense-only-v1,
// hybrid-rrf-v1, and explicit rerank-v1/dense-rerank-v1 with a matching SearchProfile.
// Identifier priority is unsupported. Reranking bounds the pool separately per normalized
// query, then fuses reranker ranks with RRF k=60 (ties by canonical MemoryRef key).
// All queries share the output budget; oversized whole items are skipped, never clipped.
// Zero MaxItems and MaxTokens mean the defaults (see Normalize).
type RecallRequest struct {
	SpaceID           string         `json:"space_id"`
	Queries           []string       `json:"queries"`
	Position          string         `json:"position,omitempty"` // must be empty in v1: Distance stays nil, reason position_unknown
	Mode              string         `json:"mode,omitempty"`     // "" or current; historical is unsupported
	Kinds             []string       `json:"kinds,omitempty"`    // empty or belief
	Statuses          []string       `json:"statuses,omitempty"` // current-head statuses to include; default active, disputed, completed
	MaxItems          int            `json:"max_items,omitempty"`
	MaxTokens         int            `json:"max_tokens,omitempty"`
	Continuation      string         `json:"continuation,omitempty"` // paging is unsupported: non-empty is rejected
	LexicalGeneration string         `json:"lexical_generation,omitempty"`
	VectorGeneration  string         `json:"vector_generation,omitempty"`
	Strategy          SearchStrategy `json:"strategy,omitempty"`
}

// DefaultRecallStatuses are the statuses recalled when Statuses is empty.
func DefaultRecallStatuses() []string {
	return []string{StatusActive, StatusDisputed, StatusCompleted}
}

// Normalize applies the defaults: Statuses, MaxItems and MaxTokens.
func (r RecallRequest) Normalize() RecallRequest {
	if len(r.Statuses) == 0 {
		r.Statuses = DefaultRecallStatuses()
	}
	if r.MaxItems == 0 {
		r.MaxItems = DefaultRecallItems
	}
	if r.MaxTokens == 0 {
		r.MaxTokens = DefaultRecallTokens
	}
	return r
}

// Validate rejects what v1 cannot honour. Negative or over-maximum budgets are rejected,
// not clamped.
func (r RecallRequest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("recall: "+format+": %w", append(a, ErrInvalid)...)
	}
	if r.SpaceID == "" {
		return bad("space_id is required")
	}
	if r.Mode != "" && r.Mode != "current" {
		return bad("mode %q is not supported in v1", r.Mode)
	}
	for _, k := range r.Kinds {
		if k != RecallKindBelief {
			return bad("kind %q is not supported in v1", k)
		}
	}
	if r.Position != "" {
		return bad("position is not supported in v1")
	}
	if r.Continuation != "" {
		return bad("continuation is not supported in v1")
	}
	if n := len(r.Queries); n < 1 || n > MaxRecallQueries {
		return bad("1..%d queries are required", MaxRecallQueries)
	}
	for _, q := range r.Queries {
		if strings.TrimSpace(q) == "" {
			return bad("a query must not be blank")
		}
		if n := len(q); n < 1 || n > MaxRecallQueryBytes || !utf8.ValidString(q) {
			return bad("a query must be 1..%d bytes of UTF-8", MaxRecallQueryBytes)
		}
	}
	seen := map[string]bool{}
	for _, s := range r.Statuses {
		if !knownStatus(s) {
			return bad("unknown status %q", s)
		}
		if seen[s] {
			return bad("duplicate status %q", s)
		}
		seen[s] = true
	}
	n := r.Normalize()
	if n.MaxItems < 1 || n.MaxItems > MaxRecallItems || n.MaxTokens < 1 || n.MaxTokens > MaxRecallTokens {
		return bad("budget out of range")
	}
	if _, err := EffectiveStrategy(r.Strategy); err != nil {
		return err
	}
	return nil
}

// RecallItem is one recalled memory without quotes. In v1 Resolution is "full" and Text is the
// canonical Statement of Ref.
type RecallItem struct {
	Ref          MemoryRef `json:"ref"`
	Kind         string    `json:"kind"`
	Text         string    `json:"text"`
	Resolution   string    `json:"resolution"`
	HomeContexts []string  `json:"home_context_ids,omitempty"`
	Distance     *float64  `json:"distance,omitempty"` // nil = no context path / unknown
	// DistanceReason explains a nil Distance: position_unknown|no_path|search_limit.
	DistanceReason string `json:"distance_reason,omitempty"`
	// DistanceExact is true only when Distance is a proven shortest path.
	DistanceExact bool        `json:"distance_exact,omitempty"`
	Status        string      `json:"status"`
	Basis         Basis       `json:"basis,omitempty"`
	Attribution   Attribution `json:"attribution,omitempty"`
	RecordKind    string      `json:"record_kind,omitempty"`
	Scope         Scope       `json:"scope"`
	ValidFrom     *time.Time  `json:"valid_from,omitempty"`
	ValidUntil    *time.Time  `json:"valid_until,omitempty"`
	OccurredAt    *time.Time  `json:"occurred_at,omitempty"`
	// Precision of the three times above; "" = not claimed. A "day" time is a date encoded as
	// 00:00:00Z and must be shown as a date, not as a moment.
	ValidFromPrecision  TimePrecision `json:"valid_from_precision,omitempty"`
	ValidUntilPrecision TimePrecision `json:"valid_until_precision,omitempty"`
	OccurredAtPrecision TimePrecision `json:"occurred_at_precision,omitempty"`
	Freshness           Freshness     `json:"freshness"`
	Routes              []string      `json:"routes"` // lexical|vector|entity|context|assoc
	CanDrillDown        bool          `json:"can_drill_down"`
	Corrections         []MemoryRef   `json:"corrections,omitempty"`
}

// RecallResult is the single page of recall. Coverage.NoContinuation is set on truncated
// results; paging is unsupported. Status: matches|no_matches_in_searched_slice|partial_index|
// budget_exhausted|route_failed|route_unavailable. Output items win over partial coverage.
// Freshness/protection/candidate cuts yield partial_index on an empty result, not budget_exhausted.
type RecallResult struct {
	Status   string         `json:"status"`
	Items    []RecallItem   `json:"items"`
	Limits   AppliedLimits  `json:"limits"`
	Coverage SearchCoverage `json:"coverage"`
}
