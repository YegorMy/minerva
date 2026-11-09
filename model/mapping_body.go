package model

// RFC-014 P2.2b-b2: the canonical, versioned body of a recorded mapping. RecordMapping stores
// exactly these bytes (BodySHA256 = sha256 of them); P2.3 apply reads them back with
// DecodeMappingBody. It carries the same PlanMember / SpanRef values MapOutput produces, so it
// invents no mapping semantics.

import "errors"

// MappingBodyVersion names the body encoding.
const MappingBodyVersion = "mapping_body/1"

// Outcomes of a mapping body (the extraction.Output* values).
const (
	MappingEmpty       = "empty"
	MappingAllRejected = "all_rejected"
	MappingMapped      = "mapped"
)

// MappingMember is one accepted item: the planned write and the spans its evidence resolved to.
type MappingMember struct {
	Member PlanMember `json:"member"`
	Spans  []SpanRef  `json:"spans"`
}

// MappingDisposition is the per-item verdict, in output order (the extraction.ItemVerdict
// fields). Reason/Cause are the rejection reason and, for evidence_unresolved, the original
// code; Notes are the accepted-with-caveat reasons. Only item-level evidence outcomes are
// recorded: the resolver may stop at its first failure, so no per-quote counts exist.
// The body holds extracted text: never print it.
type MappingDisposition struct {
	LocalID  string       `json:"local_id"`
	Rejected bool         `json:"rejected"`
	Reason   ReasonCode   `json:"reason"`
	Cause    ReasonCode   `json:"cause"`
	Notes    []ReasonCode `json:"notes"`
}

// MappingBody is the canonical mapping body. Outcome is explicit (never inferred from
// len(Members)); Members are the accepted items in output order and correspond exactly to the
// accepted local ids of Dispositions, which cover every item. Time precisions of a member are
// the distinct OccurredAtPrecision / ValidFromPrecision of its BeliefWrite.
type MappingBody struct {
	Version      string               `json:"version"`
	Outcome      string               `json:"outcome"`
	Members      []MappingMember      `json:"members"`
	Dispositions []MappingDisposition `json:"dispositions"`
}

// MappingMeta is the record metadata derived from a body.
type MappingMeta struct {
	Outcome                                  string
	ItemsTotal, ItemsAccepted, ItemsRejected int
	Counts, EvidenceCauses                   []ReasonCount // sorted by reason
}

// Meta derives the metadata of the body (Counts = rejection reasons plus accepted-item notes,
// EvidenceCauses = causes behind evidence_unresolved) and reports any inconsistency between
// Outcome, Members and Dispositions as ErrInvalid.
func (b MappingBody) Meta() (MappingMeta, error) { return MappingMeta{}, errMappingBodyStub }

// CheckBody requires that the record metadata equals the metadata derived from the body and
// that BodySHA256 is the digest of raw.
func (r MappingRecord) CheckBody(raw []byte) error { return errMappingBodyStub }

var errMappingBodyStub = errors.New("mapping body: not implemented")

// EncodeMappingBody is the canonical JSON of b: fixed field order, no HTML escaping, no
// trailing newline; nil slices encode as empty arrays so the encoding is stable.
func EncodeMappingBody(b MappingBody) ([]byte, error) { return nil, errMappingBodyStub }

// DecodeMappingBody strictly decodes a body (unknown fields, trailing data and a wrong version
// are errors wrapping ErrInvalid).
func DecodeMappingBody(raw []byte) (MappingBody, error) { return MappingBody{}, errMappingBodyStub }

// encodeUnchecked is the stub counterpart used by tests to build inconsistent bodies.
func encodeUnchecked(b MappingBody) ([]byte, error) { return nil, errMappingBodyStub }
