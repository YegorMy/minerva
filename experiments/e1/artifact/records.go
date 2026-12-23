package artifact

import (
	"fmt"
	"github.com/YegorMy/minerva/model"
	"regexp"
	"time"
)

// RecordsSchema is the records storage format. The schema id is carried by the journal
// result and the file name, not repeated on every line.
const (
	RecordsSchema    = "e1-records/2"
	ProvenanceSchema = "e1-provenance/1"

	FlagInferenceSourceCount = "inference_source_count_violation"

	ReasonCitationUnresolved = "citation_unresolved"
	ReasonInvalidDate        = "invalid_date"
	ReasonCapExceeded        = "cap_exceeded"
)

// Record is one admitted memory record. This is the explicit storage allowlist; the model's
// quotes never appear here (see Provenance).
type Record struct {
	UnitID      string          `json:"unit_id"`
	TaskID      string          `json:"task_id"`
	AttemptID   string          `json:"attempt_id"`
	RecordIndex int             `json:"record_index"`
	Arm         string          `json:"arm"`
	ReplicateID string          `json:"replicate_id"`
	SnapshotID  string          `json:"snapshot_id"`
	ContextID   string          `json:"context_id"`
	SegmentID   string          `json:"segment_id"`
	Text        string          `json:"text"`
	Basis       string          `json:"basis"`
	RecordKind  string          `json:"record_kind"`
	Subject     string          `json:"subject"`
	Attribution string          `json:"attribution"`
	Scope       string          `json:"scope"`
	ValidFrom   *string         `json:"valid_from"`
	ValidTo     *string         `json:"valid_to"`
	Citations   []model.SpanRef `json:"citations"`
	Flags       []string        `json:"flags"`
}

var (
	bases = map[string]bool{"reported": true, "observed": true, "inferred": true}
	kinds = map[string]bool{"preference": true, "decision": true, "commitment": true, "plan": true,
		"fact": true, "opinion": true, "correction": true, "other": true}
	dateRE = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// ValidDate reports whether s is a calendar-correct YYYY-MM-DD or an RFC 3339 timestamp.
func ValidDate(s string) bool {
	if dateRE.MatchString(s) {
		_, err := time.Parse("2006-01-02", s)
		return err == nil
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// Validate checks one record's shape and internal consistency (unit_id derives from task_id
// and record_index; citations unique and ordered ranges; dates valid; known flags).
func (r Record) Validate() error {
	want, err := UnitID(r.TaskID, r.RecordIndex)
	if err != nil || r.UnitID != want || r.RecordIndex < 0 {
		return formatErr("unit_id does not match task_id and record_index")
	}
	if !IsSHA256(r.TaskID) || r.AttemptID == "" || (r.Arm != "A" && r.Arm != "B") || r.ReplicateID == "" ||
		r.SnapshotID == "" || r.ContextID == "" || r.SegmentID == "" || r.Text == "" || r.Subject == "" || r.Attribution == "" {
		return formatErr("record has empty required fields")
	}
	if !bases[r.Basis] || !kinds[r.RecordKind] {
		return formatErr("unknown basis or record_kind")
	}
	for _, d := range []*string{r.ValidFrom, r.ValidTo} {
		if d != nil && !ValidDate(*d) {
			return formatErr("invalid date")
		}
	}
	if len(r.Citations) == 0 {
		return formatErr("record has no citations")
	}
	// Identity of a citation is its five canonical fields; PartSHA256 is a diagnostic.
	type spanKey struct {
		event      string
		rev        int64
		part, a, b int
	}
	type evKey struct {
		event string
		rev   int64
	}
	seen := map[spanKey]bool{}
	events := map[evKey]bool{}
	for _, c := range r.Citations {
		k := spanKey{c.EventID, c.Revision, c.PartIndex, c.Start, c.End}
		if c.ValidateShape() != nil || seen[k] || (c.PartSHA256 != "" && !IsSHA256(c.PartSHA256)) {
			return formatErr("bad or duplicate citation")
		}
		seen[k] = true
		events[evKey{c.EventID, c.Revision}] = true
	}
	needFlag := r.Basis == "inferred" && len(events) < 2
	have := false
	for _, f := range r.Flags {
		if f != FlagInferenceSourceCount || have {
			return formatErr("unknown or repeated flag")
		}
		have = true
	}
	if needFlag != have {
		return formatErr("inference flag does not match the distinct source events")
	}
	return nil
}

// ReadRecords strictly parses a records.jsonl.
func ReadRecords(b []byte) ([]Record, error) {
	var out []Record
	idx := map[int]bool{}
	err := DecodeJSONL(b, func(l []byte) error {
		var r Record
		if err := DecodeStrict(l, &r); err != nil {
			return err
		}
		if err := r.Validate(); err != nil {
			return err
		}
		if idx[r.RecordIndex] {
			return formatErr("duplicate record_index")
		}
		idx[r.RecordIndex] = true
		out = append(out, r)
		return nil
	})
	return out, err
}

// EncodeRecords writes records.jsonl bytes, validating each record. Nil slices become [].
func EncodeRecords(rs []Record) ([]byte, error) {
	var out []byte
	for _, r := range rs {
		if r.Flags == nil {
			r.Flags = []string{}
		}
		if err := r.Validate(); err != nil {
			return nil, err
		}
		l, err := JSONLine(r)
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}

// Provenance is closed diagnostics for one citation of one record; it is never put in a
// model payload. Key: (unit_id, attempt_id, citation_index).
type Provenance struct {
	UnitID                string `json:"unit_id"`
	AttemptID             string `json:"attempt_id"`
	CitationIndex         int    `json:"citation_index"`
	OriginalSourceIndices []int  `json:"original_source_indices"`
	Alias                 string `json:"alias"`
	QuoteSHA256           string `json:"quote_sha256"`
	Quote                 string `json:"quote"`
	ExtraMatchCount       int    `json:"extra_match_count"`
	DuplicateCount        int    `json:"duplicate_count"`
}

// Validate checks one provenance row.
func (p Provenance) Validate() error {
	if !IsSHA256(p.UnitID) || p.AttemptID == "" || p.CitationIndex < 0 || p.Alias == "" || !IsSHA256(p.QuoteSHA256) ||
		p.Quote == "" || p.QuoteSHA256 != SHA256Hex([]byte(p.Quote)) || p.ExtraMatchCount < 0 || p.DuplicateCount < 0 ||
		len(p.OriginalSourceIndices) == 0 {
		return formatErr("bad provenance row")
	}
	for _, i := range p.OriginalSourceIndices {
		if i < 0 {
			return formatErr("bad provenance row")
		}
	}
	return nil
}

// ReadProvenance strictly parses a provenance.jsonl.
func ReadProvenance(b []byte) ([]Provenance, error) {
	var out []Provenance
	seen := map[string]bool{}
	err := DecodeJSONL(b, func(l []byte) error {
		var p Provenance
		if err := DecodeStrict(l, &p); err != nil {
			return err
		}
		if err := p.Validate(); err != nil {
			return err
		}
		k := fmt.Sprintf("%s/%s/%d", p.UnitID, p.AttemptID, p.CitationIndex)
		if seen[k] {
			return formatErr("duplicate provenance key")
		}
		seen[k] = true
		out = append(out, p)
		return nil
	})
	return out, err
}

// EncodeProvenance writes provenance.jsonl bytes.
func EncodeProvenance(ps []Provenance) ([]byte, error) {
	var out []byte
	for _, p := range ps {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		l, err := JSONLine(p)
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}
