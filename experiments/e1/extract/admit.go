package extract

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/model"
)

// TaskMeta identifies the attempt whose output is being admitted.
type TaskMeta struct {
	TaskID, AttemptID, Arm, ReplicateID string
	SnapshotID, ContextID, SegmentID    string
}

// modelRecords is the decoded extraction response (schema minerva.e1.extraction/v1).
type modelRecords struct {
	Records []modelRecord `json:"records"`
}

type modelRecord struct {
	Text        string        `json:"text"`
	Basis       string        `json:"basis"`
	RecordKind  string        `json:"record_kind"`
	Subject     string        `json:"subject"`
	Attribution string        `json:"attribution"`
	Scope       string        `json:"scope"`
	ValidFrom   *string       `json:"valid_from"`
	ValidTo     *string       `json:"valid_to"`
	Sources     []modelSource `json:"sources"`
}

type modelSource struct {
	EventID string `json:"event_id"`
	Quote   string `json:"quote"`
}

// Admission is the outcome of admitting one response.
type Admission struct {
	Records    []artifact.Record
	Provenance []artifact.Provenance
	Rejected   []artifact.Rejection
	Flagged    int
}

// Admit applies the admission rules of RFC-012 section 6 to a schema-valid response payload.
// aliases maps wire event ids to their slices; canon returns the bytes of a canonical part.
// Per citation the first byte-exact match inside the alias slice is used; further matches
// (overlapping ones included) are only counted. Any unresolved citation rejects the whole
// record (citation_unresolved), then dates are checked (invalid_date). Inferred records with
// fewer than two distinct (event, revision) pairs are kept and flagged. record_index is the
// index in the model's output, so rejected indices leave gaps.
func Admit(payload []byte, m TaskMeta, aliases map[string]artifact.Alias, canon func(sha string) ([]byte, error)) (Admission, error) {
	var out Admission
	var mr modelRecords
	if err := json.Unmarshal(payload, &mr); err != nil {
		return out, fmt.Errorf("extract: payload is not an extraction response")
	}
	for i, r := range mr.Records {
		cites, prov, ok, err := resolve(r.Sources, aliases, canon)
		if err != nil {
			return out, err
		}
		if !ok {
			out.Rejected = append(out.Rejected, artifact.Rejection{Index: i, ReasonCode: artifact.ReasonCitationUnresolved})
			continue
		}
		if (r.ValidFrom != nil && !artifact.ValidDate(*r.ValidFrom)) || (r.ValidTo != nil && !artifact.ValidDate(*r.ValidTo)) {
			out.Rejected = append(out.Rejected, artifact.Rejection{Index: i, ReasonCode: artifact.ReasonInvalidDate})
			continue
		}
		uid, err := artifact.UnitID(m.TaskID, i)
		if err != nil {
			return out, err
		}
		flags := []string{}
		if r.Basis == "inferred" {
			type ev struct {
				e string
				r int64
			}
			distinct := map[ev]bool{}
			for _, c := range cites {
				distinct[ev{c.EventID, c.Revision}] = true
			}
			if len(distinct) < 2 {
				flags = append(flags, artifact.FlagInferenceSourceCount)
				out.Flagged++
			}
		}
		for k := range prov {
			prov[k].UnitID, prov[k].AttemptID = uid, m.AttemptID
		}
		out.Records = append(out.Records, artifact.Record{
			UnitID: uid, TaskID: m.TaskID, AttemptID: m.AttemptID, RecordIndex: i, Arm: m.Arm, ReplicateID: m.ReplicateID,
			SnapshotID: m.SnapshotID, ContextID: m.ContextID, SegmentID: m.SegmentID, Text: r.Text, Basis: r.Basis,
			RecordKind: r.RecordKind, Subject: r.Subject, Attribution: r.Attribution, Scope: r.Scope,
			ValidFrom: r.ValidFrom, ValidTo: r.ValidTo, Citations: cites, Flags: flags})
		out.Provenance = append(out.Provenance, prov...)
	}
	return out, nil
}

// resolve returns the deduplicated citations of a record with their provenance rows (unit and
// attempt ids are filled by the caller), or ok=false when any source does not resolve.
func resolve(srcs []modelSource, aliases map[string]artifact.Alias, canon func(string) ([]byte, error)) ([]model.SpanRef, []artifact.Provenance, bool, error) {
	var cites []model.SpanRef
	var prov []artifact.Provenance
	index := map[model.SpanRef]int{}
	for j, s := range srcs {
		a, ok := aliases[s.EventID]
		if !ok || s.Quote == "" {
			return nil, nil, false, nil
		}
		whole, err := canon(a.CanonicalTextSHA256)
		if err != nil {
			return nil, nil, false, err
		}
		if a.SliceEnd > len(whole) {
			return nil, nil, false, fmt.Errorf("extract: alias slice outside canonical text")
		}
		text, q := whole[a.SliceStart:a.SliceEnd], []byte(s.Quote)
		at := bytes.Index(text, q)
		if at < 0 {
			return nil, nil, false, nil
		}
		extra := 0
		for from := at + 1; from <= len(text); {
			k := bytes.Index(text[from:], q)
			if k < 0 {
				break
			}
			extra++
			from += k + 1
		}
		ref := model.SpanRef{EventID: a.EventID, Revision: a.Revision, PartIndex: a.PartIndex, Start: a.SliceStart + at, End: a.SliceStart + at + len(q)}
		if k, dup := index[ref]; dup {
			prov[k].OriginalSourceIndices = append(prov[k].OriginalSourceIndices, j)
			prov[k].DuplicateCount++
			continue
		}
		index[ref] = len(cites)
		cites = append(cites, ref)
		prov = append(prov, artifact.Provenance{CitationIndex: len(prov), OriginalSourceIndices: []int{j}, Alias: s.EventID,
			QuoteSHA256: artifact.SHA256Hex(q), Quote: s.Quote, ExtraMatchCount: extra})
	}
	return cites, prov, true, nil
}
