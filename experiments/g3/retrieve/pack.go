package retrieve

import (
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/model"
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
func RenderTime(t time.Time, p model.TimePrecision) (string, bool) {
	switch p {
	case model.PrecisionDay:
		return t.UTC().Format("2006-01-02"), true
	case model.PrecisionInstant:
		return t.UTC().Format("2006-01-02T15:04:05Z"), true
	}
	return "", false
}

type ContextID string

// CitationTarget resolves a context id: exactly one of Span, Mem.
type CitationTarget struct {
	Span    *model.SpanRef
	Mem     *model.MemoryRef
	TextSHA ident.SHA256
}

func (t CitationTarget) Validate() error {
	if (t.Span == nil) == (t.Mem == nil) {
		return ident.Fail(ident.CodeProtocol, "citation target needs exactly one ref")
	}
	return nil
}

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
	Ranked        []ContextID   `json:"ranked"`
	Included      []ContextID   `json:"included"`
	Oversized     []ContextID   `json:"oversized"`
	BudgetDropped []ContextID   `json:"budget_dropped"`
	Routes        []RouteStatus `json:"routes"`
	Holes         int           `json:"holes"`
	PlanUnknown   bool          `json:"plan_unknown"`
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

// RetrievalRecord is the durable private stage re-read before answering.
type RetrievalRecord struct {
	TaskID     string            `json:"task_id"`
	Question   question.OpaqueID `json:"question"`
	QuerySHA   ident.SHA256      `json:"query_sha256"`
	PolicyID   ident.SHA256      `json:"policy_id"`
	StoreID    ident.SHA256      `json:"store_id"`
	PayloadSHA ident.SHA256      `json:"payload_sha256"`
	MapSHA     ident.SHA256      `json:"map_sha256"`
	DiagSHA    ident.SHA256      `json:"diag_sha256"`
	Reason     EmptyReason       `json:"reason"`
	Delivered  int               `json:"delivered"`
}
