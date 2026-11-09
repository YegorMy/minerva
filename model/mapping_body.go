package model

// RFC-014 P2.2b-b2: the canonical, versioned body of a recorded mapping. RecordMapping stores
// exactly these bytes (BodySHA256 = sha256 of them); P2.3 apply reads them back with
// DecodeMappingBody. It carries the same PlanMember / SpanRef values MapOutput produces, so it
// invents no mapping semantics.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
)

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

func mappingInvalid(format string, a ...any) error {
	return fmt.Errorf("mapping body: "+format+": %w", append(a, ErrInvalid)...)
}

func sortedCounts(m map[ReasonCode]int) []ReasonCount {
	out := make([]ReasonCount, 0, len(m))
	for r, n := range m {
		out = append(out, ReasonCount{Reason: r, N: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })
	return out
}

// Meta derives the metadata of the body (Counts = rejection reasons plus accepted-item notes,
// EvidenceCauses = causes behind evidence_unresolved) and reports any inconsistency between
// Outcome, Members and Dispositions as ErrInvalid. Errors never carry extracted text.
func (b MappingBody) Meta() (MappingMeta, error) {
	if b.Version != MappingBodyVersion {
		return MappingMeta{}, mappingInvalid("version")
	}
	m := MappingMeta{ItemsTotal: len(b.Dispositions)}
	counts, causes := map[ReasonCode]int{}, map[ReasonCode]int{}
	seen := map[string]bool{}
	var accepted []string
	for _, d := range b.Dispositions {
		if d.LocalID == "" || seen[d.LocalID] {
			return MappingMeta{}, mappingInvalid("empty or duplicate local id")
		}
		seen[d.LocalID] = true
		if d.Rejected {
			if d.Reason == "" || len(d.Notes) != 0 {
				return MappingMeta{}, mappingInvalid("rejected item needs a reason and no notes")
			}
			m.ItemsRejected++
			counts[d.Reason]++
			if d.Reason == ReasonEvidenceUnresolved && d.Cause != "" {
				causes[d.Cause]++
			}
			continue
		}
		if d.Reason != "" || d.Cause != "" {
			return MappingMeta{}, mappingInvalid("accepted item carries a rejection reason")
		}
		m.ItemsAccepted++
		accepted = append(accepted, d.LocalID)
		for _, n := range d.Notes {
			counts[n]++
		}
	}
	if len(b.Members) != len(accepted) {
		return MappingMeta{}, mappingInvalid("members do not match the accepted items")
	}
	for i, mm := range b.Members {
		if mm.Member.Key.Local != accepted[i] {
			return MappingMeta{}, mappingInvalid("members do not match the accepted items")
		}
	}
	switch {
	case m.ItemsTotal == 0:
		m.Outcome = MappingEmpty
	case m.ItemsAccepted == 0:
		m.Outcome = MappingAllRejected
	default:
		m.Outcome = MappingMapped
	}
	if b.Outcome != m.Outcome {
		return MappingMeta{}, mappingInvalid("outcome %q does not match the dispositions", b.Outcome)
	}
	m.Counts, m.EvidenceCauses = sortedCounts(counts), sortedCounts(causes)
	return m, nil
}

func sameCounts(a, b []ReasonCount) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// CheckBody requires that the record metadata equals the metadata derived from the body and
// that BodySHA256 is the digest of raw.
func (r MappingRecord) CheckBody(raw []byte) error {
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != r.BodySHA256 {
		return mappingInvalid("body digest")
	}
	b, err := DecodeMappingBody(raw)
	if err != nil {
		return err
	}
	m, err := b.Meta()
	if err != nil {
		return err
	}
	if r.Outcome != m.Outcome || r.ItemsTotal != m.ItemsTotal || r.ItemsAccepted != m.ItemsAccepted || r.ItemsRejected != m.ItemsRejected ||
		!sameCounts(r.Counts, m.Counts) || !sameCounts(r.EvidenceCauses, m.EvidenceCauses) {
		return mappingInvalid("record metadata is not derived from the body")
	}
	return nil
}

func normalizeBody(b MappingBody) MappingBody {
	if b.Members == nil {
		b.Members = []MappingMember{}
	}
	if b.Dispositions == nil {
		b.Dispositions = []MappingDisposition{}
	}
	ms := make([]MappingMember, len(b.Members))
	for i, m := range b.Members {
		if m.Spans == nil {
			m.Spans = []SpanRef{}
		}
		ms[i] = m
	}
	b.Members = ms
	ds := make([]MappingDisposition, len(b.Dispositions))
	for i, d := range b.Dispositions {
		if d.Notes == nil {
			d.Notes = []ReasonCode{}
		}
		ds[i] = d
	}
	b.Dispositions = ds
	return b
}

// encodeUnchecked is the canonical marshal without the consistency checks (tests build
// inconsistent bodies with it).
func encodeUnchecked(b MappingBody) ([]byte, error) { return CanonicalWireJSON(normalizeBody(b)) }

// EncodeMappingBody is the canonical JSON of b: fixed field order, no HTML escaping, no
// trailing newline; nil slices encode as empty arrays so the encoding is stable. An
// inconsistent body does not encode.
func EncodeMappingBody(b MappingBody) ([]byte, error) {
	if _, err := b.Meta(); err != nil {
		return nil, err
	}
	return encodeUnchecked(b)
}

// DecodeMappingBody strictly decodes a body (unknown fields, trailing data, a wrong version
// and any Members/Dispositions/Outcome inconsistency are errors wrapping ErrInvalid).
func DecodeMappingBody(raw []byte) (MappingBody, error) {
	var b MappingBody
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&b); err != nil {
		return MappingBody{}, mappingInvalid("cannot decode")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return MappingBody{}, mappingInvalid("trailing data")
	}
	if _, err := b.Meta(); err != nil {
		return MappingBody{}, err
	}
	return b, nil
}
