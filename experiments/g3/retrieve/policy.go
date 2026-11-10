// Package retrieve runs the H1 retrieval policy through the product APIs only, packs the
// result into one exact-size serialized context and records it durably. It never imports the
// suite (Gold) package.
package retrieve

import (
	"context"
	"errors"
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/model"
)

var errNotImplemented = errors.New("not implemented")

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
func DefaultH1() RetrievalPolicy { return RetrievalPolicy{} }

// ID is the content identity of the policy.
func (p RetrievalPolicy) ID() ident.SHA256 { return "" }

// SearchProfile derives the store search profile for the policy and adapter profile ids.
func (p RetrievalPolicy) SearchProfile(embeddingID, rerankerID string) model.SearchProfile {
	return model.SearchProfile{}
}

// RouteStatus is the honest state of one route: ok|failed|unavailable|partial|lagging.
type RouteStatus struct {
	Route, Status string
	Partial       bool
	Limit         string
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

// Service is the product API surface retrieval uses; *minerva.Service satisfies it.
type Service interface {
	store.Service
	SearchEvidence(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error)
	Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (model.RecallResult, error)
	Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error)
	OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error)
}

// Retrieve verifies the store identity, then runs the arm's fixed calls for one question.
func Retrieve(ctx context.Context, svc Service, p RetrievalPolicy, b store.StoreBinding, want store.StoreIndexIdentity, k store.CellKey, q question.Question) (Candidates, error) {
	return Candidates{}, errNotImplemented
}
