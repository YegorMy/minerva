package pilotrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/model"
	"aluna/minerva/rerank"
)

// UnitRenderSpec is the pinned layout text of a serialized unit; UnitRenderSHA is its sha256 and
// goes into pilot.AnswerSettings.UnitRenderSHA. A golden test pins the actual bytes.
const UnitRenderSpec = `lme-unit/1
One compact JSON object per unit, fields in this order:
  sources_at: [{session_time, session_ordinal, turn_ordinal, role}...] all source tuples sorted by (time, session ordinal, turn ordinal)
  text
  derived units only: basis, record_kind, subject, attribution, scope, valid_from, valid_to, flags (omitted when empty)
  sources: [{event_id, revision, part_index, utf8_start, utf8_end}...] citation refs in unit order
The header (sources_at) is part of the unit and counts toward the byte cap. A unit is never truncated: it fits whole or is skipped.
Container: {"memory":[unit,...]} ; selection by rerank score (ties by unit id) under the cap, then chronological presentation (chronological/1).
`

// UnitRenderSHA is the pinned hash of UnitRenderSpec.
func UnitRenderSHA() string { return sha([]byte(UnitRenderSpec)) }

// Unit is a candidate memory unit with the source tuples needed for its header.
type Unit struct {
	ID      string
	Text    string
	Refs    []model.SpanRef
	Sources []pilot.SourceTuple
	Meta    *harness.Metadata // nil for a raw canonical chunk
}

type headerTuple struct {
	SessionTime    string `json:"session_time"`
	SessionOrdinal int    `json:"session_ordinal"`
	TurnOrdinal    int    `json:"turn_ordinal"`
	Role           string `json:"role"`
}

type refOut struct {
	EventID   string `json:"event_id"`
	Revision  int64  `json:"revision"`
	PartIndex int    `json:"part_index"`
	Start     int    `json:"utf8_start"`
	End       int    `json:"utf8_end"`
}

type rawUnit struct {
	SourcesAt []headerTuple `json:"sources_at"`
	Text      string        `json:"text"`
	Sources   []refOut      `json:"sources"`
}

type derivedUnit struct {
	SourcesAt   []headerTuple `json:"sources_at"`
	Text        string        `json:"text"`
	Basis       string        `json:"basis"`
	RecordKind  string        `json:"record_kind"`
	Subject     string        `json:"subject"`
	Attribution string        `json:"attribution"`
	Scope       string        `json:"scope"`
	ValidFrom   *string       `json:"valid_from"`
	ValidTo     *string       `json:"valid_to"`
	Flags       []string      `json:"flags,omitempty"`
	Sources     []refOut      `json:"sources"`
}

func compact(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

// RenderUnit serializes one unit with its header (date, role, ordinals) and metadata. It is the
// serialization that selection measures, so headers consume the cap.
func RenderUnit(u Unit) ([]byte, error) {
	if u.ID == "" || u.Text == "" || !utf8.ValidString(u.Text) || len(u.Refs) == 0 || len(u.Sources) == 0 {
		return nil, fmt.Errorf("unit %q: id, text, refs and source tuples are required", u.ID)
	}
	var hdr []headerTuple
	for _, s := range pilot.SortSources(u.Sources) {
		hdr = append(hdr, headerTuple(s))
	}
	refs := make([]refOut, len(u.Refs))
	for i, r := range u.Refs {
		if err := r.ValidateShape(); err != nil {
			return nil, err
		}
		refs[i] = refOut{r.EventID, r.Revision, r.PartIndex, r.Start, r.End}
	}
	if u.Meta == nil {
		return compact(rawUnit{hdr, u.Text, refs})
	}
	m := u.Meta
	return compact(derivedUnit{hdr, u.Text, m.Basis, m.RecordKind, m.Subject, m.Attribution, m.Scope, m.ValidFrom, m.ValidTo, m.Flags, refs})
}

// Packed is the selected, chronologically presented memory payload and its diagnostics.
type Packed struct {
	Payload          []byte
	SHA256           string
	Included         []Unit // presentation (chronological) order
	RankedIDs        []string
	OversizedIDs     []string
	BudgetDroppedIDs []string
	Candidates       int
}

// SelectAndPack implements e1-score-pack-headers/1 followed by chronological/1: candidates
// (at most 50, scores aligned) are ranked by score (ties by id); every unit is rendered with its
// header first; whole units are admitted in rank order while the FULL container stays within
// budget bytes (an oversized unit is skipped and the scan continues); the admitted set is then
// only permuted into ascending (anchor, id) order. The refs are unchanged.
func SelectAndPack(units []Unit, scores []float64, budget int) (Packed, error) {
	var out Packed
	empty := []byte(`{"memory":[]}`)
	if len(units) != len(scores) || len(units) > harness.MaxCandidates || budget < len(empty) || budget > harness.MaxMemoryBytes {
		return out, errors.New("pack: bad candidate set or budget")
	}
	keys := make([]string, len(units))
	items := make([][]byte, len(units))
	for i, u := range units {
		keys[i] = u.ID
		b, err := RenderUnit(u)
		if err != nil {
			return out, err
		}
		items[i] = b
	}
	order, err := rerank.Order(scores, keys)
	if err != nil {
		return out, err
	}
	out.Candidates = len(units)
	size := len(empty)
	var picked []int
	for _, i := range order {
		out.RankedIDs = append(out.RankedIDs, keys[i])
		add := len(items[i])
		if len(picked) > 0 {
			add++ // comma
		}
		if len(empty)+len(items[i]) > budget {
			out.OversizedIDs = append(out.OversizedIDs, keys[i])
			continue
		}
		if size+add > budget {
			out.BudgetDroppedIDs = append(out.BudgetDroppedIDs, keys[i])
			continue
		}
		size += add
		picked = append(picked, i)
	}
	var cmpErr error
	sort.SliceStable(picked, func(a, b int) bool {
		less, err := pilot.UnitLess(units[picked[a]].Sources, units[picked[a]].ID, units[picked[b]].Sources, units[picked[b]].ID)
		if err != nil {
			cmpErr = err
		}
		return less
	})
	if cmpErr != nil {
		return out, cmpErr
	}
	var buf bytes.Buffer
	buf.WriteString(`{"memory":[`)
	for n, i := range picked {
		if n > 0 {
			buf.WriteByte(',')
		}
		buf.Write(items[i])
		out.Included = append(out.Included, units[i])
	}
	buf.WriteString(`]}`)
	if buf.Len() > budget || buf.Len() != size {
		return out, errors.New("pack: internal size mismatch")
	}
	out.Payload = buf.Bytes()
	out.SHA256 = sha(out.Payload)
	return out, nil
}

// Allowlist is the set of citation refs present in a packed payload.
func (p Packed) Allowlist() map[model.SpanRef]bool {
	m := map[model.SpanRef]bool{}
	for _, u := range p.Included {
		for _, r := range u.Refs {
			m[refKey(r)] = true
		}
	}
	return m
}

func refKey(r model.SpanRef) model.SpanRef {
	return model.SpanRef{EventID: r.EventID, Revision: r.Revision, PartIndex: r.PartIndex, Start: r.Start, End: r.End}
}
