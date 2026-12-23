// Package retrieve runs the H1 retrieval policy through the product APIs only, packs the
// result into one exact-size serialized context and records it durably. It never imports the
// suite (Gold) package.
package retrieve

import (
	"encoding/json"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/model"
)

// RetrievalPolicy is the accepted H1 policy. Every number is frozen before cal answers exist.
type RetrievalPolicy struct {
	Strategy                         model.SearchStrategy
	DenseTopK, LexicalTopK, MaxPairs int
	RecallItems, RecallMaxTokens     int
	SearchItems, SearchMaxTokens     int
	EvidenceRefs, EvidenceMaxDepth   int
	EvidenceMaxItems, EvidenceBytes  int
	ContextCapBytes                  int
	PackOrder                        []string
}

// DefaultH1 is dense-rerank-v1, 50/0/50, Recall 20/65536, Search 50/65536, Evidence 5 refs
// depth 8 items 10 bytes 16384, context cap 16384, pack order raw, memory, evidence.
func DefaultH1() RetrievalPolicy {
	return RetrievalPolicy{Strategy: model.StrategyDenseRerankV1, DenseTopK: 50, LexicalTopK: 0, MaxPairs: 50,
		RecallItems: 20, RecallMaxTokens: 65536, SearchItems: 50, SearchMaxTokens: 65536,
		EvidenceRefs: 5, EvidenceMaxDepth: 8, EvidenceMaxItems: 10, EvidenceBytes: 16384,
		ContextCapBytes: 16384, PackOrder: []string{"raw", "memory", "evidence"}}
}

// ID is the content identity of the policy.
func (p RetrievalPolicy) ID() ident.SHA256 {
	b, _ := json.Marshal(p)
	return ident.HashBytes(append([]byte("g3-retrieval-policy/1\n"), b...))
}

// SearchProfile derives the store search profile for the policy and adapter profile ids.
func (p RetrievalPolicy) SearchProfile(embeddingID, rerankerID string) model.SearchProfile {
	sp := model.SearchProfile{EmbeddingProfileID: embeddingID, RerankerProfileID: rerankerID,
		CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: p.DenseTopK, LexicalTopK: p.LexicalTopK, MaxPairs: p.MaxPairs}
	sp.ID = model.SearchProfileID(sp)
	return sp
}

// RouteStatus is the honest state of one route: ok|failed|unavailable|partial|lagging.
type RouteStatus struct {
	Route   string `json:"route"`
	Status  string `json:"status"`
	Partial bool   `json:"partial,omitempty"`
	Limit   string `json:"limit,omitempty"`
}

// SourceTime is a known source timestamp; nil At means unknown.
type SourceTime struct {
	At        *time.Time
	Precision model.TimePrecision
}

type RawItem struct {
	Span model.SpanRef
	Text string
	Role string
	Time SourceTime
}

type MemoryItem struct {
	Ref                                                          model.MemoryRef
	Text, Status                                                 string
	Basis                                                        model.Basis
	Attribution                                                  model.Attribution
	RecordKind                                                   string
	Scope                                                        model.Scope
	OccurredAt, ValidFrom, ValidUntil                            *time.Time
	OccurredAtPrecision, ValidFromPrecision, ValidUntilPrecision model.TimePrecision
}

type EvidenceItem struct {
	Span      model.SpanRef
	Text      string
	Role      string
	Time      SourceTime
	ViaMemory model.MemoryRef
}

// Candidates are private retrieval results before packing.
type Candidates struct {
	Raw         []RawItem
	Memory      []MemoryItem
	Evidence    []EvidenceItem
	Routes      []RouteStatus
	Holes       int
	PlanUnknown bool
}

// RetrievalError is a failed/unavailable/stale route: never "no matches".
type RetrievalError struct {
	Code  ident.Code
	Route string
}

func (e *RetrievalError) Error() string { return string(e.Code) + " route " + e.Route }
