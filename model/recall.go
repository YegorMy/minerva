package model

import "fmt"

// Recall types. The fields of RecallRequest, RecallItem and RecallResult are owned by the
// retrieval architect (Sol) and may change in M1a.2; this file only fixes the checkpoint
// shape of RFC-012 §5 as amended by §11. Routes, coverage and limits reuse the evidence
// search types of index.go.

// RecallRequest asks for memory items. v1 supports the global route only.
type RecallRequest struct {
	SpaceID      string   `json:"space_id"`
	Queries      []string `json:"queries"`            // any language; RU, EN and mixed accepted directly
	Position     string   `json:"position,omitempty"` // context id; "" = unknown position (global route only)
	Mode         string   `json:"mode,omitempty"`     // current (default); historical is not supported in v1
	Kinds        []string `json:"kinds,omitempty"`    // belief|summary|source_card
	MaxItems     int      `json:"max_items"`
	MaxTokens    int      `json:"max_tokens"`
	Continuation string   `json:"continuation,omitempty"`
}

// Validate rejects what v1 cannot honour: a position and any mode other than current.
func (r RecallRequest) Validate() error {
	if r.Position != "" {
		return fmt.Errorf("recall: position is not supported in v1: %w", ErrInvalid)
	}
	if r.Mode != "" && r.Mode != "current" {
		return fmt.Errorf("recall: mode %q is not supported in v1: %w", r.Mode, ErrInvalid)
	}
	return nil
}

// RecallItem is one recalled memory without quotes.
type RecallItem struct {
	Ref          MemoryRef `json:"ref"`
	Kind         string    `json:"kind"`
	Text         string    `json:"text"`       // statement or summary at Resolution
	Resolution   string    `json:"resolution"` // full|brief|hint; brief keeps scope, attribution, status, negation
	HomeContexts []string  `json:"home_context_ids,omitempty"`
	Distance     *float64  `json:"distance,omitempty"` // nil = no context path / unknown
	// DistanceReason explains a nil Distance: position_unknown|no_path|search_limit.
	DistanceReason string `json:"distance_reason,omitempty"`
	// DistanceExact is true only when Distance is a proven shortest path.
	DistanceExact bool      `json:"distance_exact,omitempty"`
	Status        string    `json:"status"`
	Basis         Basis     `json:"basis,omitempty"`
	RecordKind    string    `json:"record_kind,omitempty"`
	Scope         *Scope    `json:"scope,omitempty"`
	Freshness     Freshness `json:"freshness"`
	Routes        []string  `json:"routes"` // lexical|vector|entity|context|assoc
	CanDrillDown  bool      `json:"can_drill_down"`
	Corrections   []string  `json:"correction_ids,omitempty"`
}

// RecallResult is one page of recall. Status: matches|no_matches_in_searched_slice|
// partial_index|budget_exhausted|route_failed; hits win over partial failures, which go to Coverage.
type RecallResult struct {
	Status   string         `json:"status"`
	Items    []RecallItem   `json:"items"`
	Limits   AppliedLimits  `json:"limits"`
	Coverage SearchCoverage `json:"coverage"`
}
