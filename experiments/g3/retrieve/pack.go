package retrieve

import (
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/model"
)

// WireItem is the only model-visible item shape, identical in all arms. Never visible: refs,
// route/provider ids, arm/extractor/store/model labels, scores, generation ids, split.
type WireItem struct {
	ID                  string     `json:"id"`
	Kind                string     `json:"kind"` // source | belief
	Text                string     `json:"text"`
	Role                string     `json:"role,omitempty"`
	Attribution         string     `json:"attribution,omitempty"`
	Basis               string     `json:"basis,omitempty"`
	Status              string     `json:"status,omitempty"`
	RecordKind          string     `json:"record_kind,omitempty"`
	Scope               *WireScope `json:"scope,omitempty"` // nil = unknown, never read as global
	SourceTime          string     `json:"source_time,omitempty"`
	OccurredAt          string     `json:"occurred_at,omitempty"`
	ValidFrom           string     `json:"valid_from,omitempty"`
	ValidUntil          string     `json:"valid_until,omitempty"`
	OccurredAtPrecision string     `json:"occurred_at_precision,omitempty"`
	ValidFromPrecision  string     `json:"valid_from_precision,omitempty"`
	ValidUntilPrecision string     `json:"valid_until_precision,omitempty"`
	SourceTimePrecision string     `json:"source_time_precision,omitempty"`
}

// WireScope: entities are opaque wire labels, not store ids.
type WireScope struct {
	Global   bool     `json:"global,omitempty"`
	Entities []string `json:"entities,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// RenderTime renders a time by its own precision: "instant" as RFC 3339 UTC, "day" as
// YYYY-MM-DD (never a moment). An empty or unknown precision claims nothing and is omitted;
// time is never derived from text and an unsupported precision is not normalized.
func RenderTime(t time.Time, p model.TimePrecision) (string, bool) { return "", false }

type ContextID string

// CitationTarget resolves a context id: exactly one of Span, Mem.
type CitationTarget struct {
	Span    *model.SpanRef
	Mem     *model.MemoryRef
	TextSHA ident.SHA256
}

func (t CitationTarget) Validate() error { return errNotImplemented }

// CitationMap is private.
type CitationMap struct{ m map[ContextID]CitationTarget }

func (m CitationMap) Resolve(id ContextID) (CitationTarget, bool) {
	t, ok := m.m[id]
	return t, ok
}

// EmptyReason says why a context holds nothing: none|no_matches|all_budget_dropped|partial_empty|route_failed.
type EmptyReason string

const (
	ReasonNone             EmptyReason = "none"
	ReasonNoMatches        EmptyReason = "no_matches"
	ReasonAllBudgetDropped EmptyReason = "all_budget_dropped"
	ReasonPartialEmpty     EmptyReason = "partial_empty"
	ReasonRouteFailed      EmptyReason = "route_failed"
)

type PackDiagnostics struct {
	Ranked, Included, Oversized, BudgetDropped []ContextID
	Routes                                     []RouteStatus
	Holes                                      int
	PlanUnknown                                bool
}

type PackedContext struct {
	Payload    []byte
	PayloadSHA ident.SHA256
	Included   []ContextID
	Map        CitationMap
	Delivered  int
	Reason     EmptyReason
	Diag       PackDiagnostics
}

// Pack is pure and deterministic: round-robin whole-item packing into ContextCapBytes of the
// exact serialized payload.
func Pack(p RetrievalPolicy, c Candidates) (PackedContext, error) {
	return PackedContext{}, errNotImplemented
}

// RetrievalRecord is the durable private stage re-read before answering.
type RetrievalRecord struct {
	TaskID                                                   string
	Question                                                 question.OpaqueID
	QuerySHA, PolicyID, StoreID, PayloadSHA, MapSHA, DiagSHA ident.SHA256
	Reason                                                   EmptyReason
	Delivered                                                int
}

// SaveRecord writes payload, map, diagnostics and record atomically; it never overwrites.
func SaveRecord(runDir string, pc PackedContext, r RetrievalRecord) error { return errNotImplemented }

// LoadRecord re-reads a record and verifies every SHA.
func LoadRecord(runDir, taskID string) (PackedContext, RetrievalRecord, error) {
	return PackedContext{}, RetrievalRecord{}, errNotImplemented
}
