package extraction

import (
	"errors"
	"fmt"
	"sort"
	"time"
	_ "time/tzdata" // calendar arithmetic must not depend on the host zoneinfo
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

// ---------------------------------------------------------------------------
// time normalization (§2.2)

// TimeNorm is the provenance of one normalized time field. Precision is instant, day or
// unknown (unknown exists only here: in a Belief an unknown time is nil with no precision).
type TimeNorm struct {
	Field          string `json:"field"`
	Method         string `json:"method"` // message_time|stated_date|anchor_offset_days|unknown
	Precision      string `json:"precision"`
	AnchorEventID  string `json:"anchor_event_id,omitempty"`
	AnchorRevision int64  `json:"anchor_revision,omitempty"`
	Zone           string `json:"zone,omitempty"`
}

// TimeResult is a normalized time. Time is nil when unknown.
type TimeResult struct {
	Time      *time.Time
	Precision model.TimePrecision
	Norm      TimeNorm
	// Notes holds time_anchor_unknown or time_zone_unknown when the field was downgraded to
	// unknown because the anchor has no time or no zone. The job's clock is never substituted.
	Notes []model.ReasonCode
}

// NormalizeTime turns an ItemTime into a time and a precision for field occurred_at or
// valid_from. An error means time_invalid (bad combination, bad date, unknown anchor alias,
// message_time for valid_from).
//
//   - message_time: the anchor event's own OccurredAt, instant; a day-precision anchor
//     (SourceTime) gives that day, precision day.
//   - stated_date: YYYY-MM-DD as 00:00:00Z, day, no zone needed.
//   - anchor_offset_days: the calendar date of the anchor in its zone plus N calendar days
//     (never +N*24h), as 00:00:00Z, day. Unknown zone -> unknown + time_zone_unknown. A
//     day-precision anchor is already a calendar date: plus N days, no zone needed.
func NormalizeTime(field string, t ItemTime, w model.WindowRef) (TimeResult, error) {
	if field != "occurred_at" && field != "valid_from" {
		return TimeResult{}, fmt.Errorf("time field %q", field)
	}
	if err := checkTimeShape(t); err != nil {
		return TimeResult{}, err
	}
	unknown := func(notes ...model.ReasonCode) TimeResult {
		return TimeResult{Norm: TimeNorm{Field: field, Method: TimeUnknown, Precision: "unknown"}, Notes: notes}
	}
	anchor := func() (model.WindowSlice, error) {
		for _, s := range w.Slices {
			if s.Alias == *t.Anchor {
				return s, nil
			}
		}
		return model.WindowSlice{}, fmt.Errorf("anchor %q is not an alias of this window", *t.Anchor)
	}
	switch t.Kind {
	case TimeUnknown:
		return unknown(), nil
	case TimeMessage:
		if field == "valid_from" {
			return TimeResult{}, fmt.Errorf("message_time cannot start validity")
		}
		s, err := anchor()
		if err != nil {
			return TimeResult{}, err
		}
		if s.SourceTime.NotAfter() { // a bound is never an event time
			return unknown(model.ReasonTimeAnchorBound), nil
		}
		if d, ok := s.SourceTime.DayTime(); ok { // a day anchor stays a day, never an instant
			return TimeResult{Time: &d, Precision: model.PrecisionDay,
				Norm: TimeNorm{Field: field, Method: TimeMessage, Precision: string(model.PrecisionDay), AnchorEventID: s.EventID, AnchorRevision: s.EventRevision}}, nil
		}
		if s.OccurredAt == nil {
			return unknown(model.ReasonTimeAnchorUnknown), nil
		}
		u := s.OccurredAt.UTC()
		return TimeResult{Time: &u, Precision: model.PrecisionInstant,
			Norm: TimeNorm{Field: field, Method: TimeMessage, Precision: string(model.PrecisionInstant), AnchorEventID: s.EventID, AnchorRevision: s.EventRevision}}, nil
	case TimeStatedDate:
		d, _ := parseDate(*t.Date) // shape already checked
		return TimeResult{Time: &d, Precision: model.PrecisionDay, Norm: TimeNorm{Field: field, Method: TimeStatedDate, Precision: string(model.PrecisionDay)}}, nil
	default: // anchor_offset_days
		s, err := anchor()
		if err != nil {
			return TimeResult{}, err
		}
		if s.SourceTime.NotAfter() {
			return unknown(model.ReasonTimeAnchorBound), nil
		}
		if base, ok := s.SourceTime.DayTime(); ok { // a calendar date as written: no zone, no shift
			d := base.AddDate(0, 0, int(*t.OffsetDays))
			return TimeResult{Time: &d, Precision: model.PrecisionDay,
				Norm: TimeNorm{Field: field, Method: TimeAnchorOffsetDays, Precision: string(model.PrecisionDay), AnchorEventID: s.EventID, AnchorRevision: s.EventRevision}}, nil
		}
		if s.OccurredAt == nil {
			return unknown(model.ReasonTimeAnchorUnknown), nil
		}
		if s.Zone == "" {
			return unknown(model.ReasonTimeZoneUnknown), nil
		}
		loc, err := time.LoadLocation(s.Zone)
		if err != nil {
			return unknown(model.ReasonTimeZoneUnknown), nil
		}
		y, m, day := s.OccurredAt.In(loc).Date()
		d := time.Date(y, m, day+int(*t.OffsetDays), 0, 0, 0, 0, time.UTC)
		return TimeResult{Time: &d, Precision: model.PrecisionDay,
			Norm: TimeNorm{Field: field, Method: TimeAnchorOffsetDays, Precision: string(model.PrecisionDay), AnchorEventID: s.EventID, AnchorRevision: s.EventRevision, Zone: s.Zone}}, nil
	}
}

// ---------------------------------------------------------------------------
// quote resolver (§2.1)

// SliceReader returns the exact bytes of one window slice from the stored event revision.
// The reader verifies PartSHA256 against the manifest and reports a mismatch as an error
// wrapping model.ErrConflict (guard_source_changed), never as a missing quote.
type SliceReader func(model.WindowSlice) ([]byte, error)

// Resolution is the outcome for one item's evidence.
type Resolution struct {
	Refs  []model.EvidenceRef // exact duplicates collapsed, order kept
	Cause model.ReasonCode    // "" when every quote resolved, else the first unresolved code
}

// ResolveEvidence maps quotes to absolute SpanRefs. Every quote must resolve: the first
// failure (item_unknown_alias, quote_not_found, quote_ambiguous) makes the whole item
// unresolved (Q6); one resolved quote never proves the rest. A source change is an error.
// resolver is the pinned ResolverVersion: quote-resolver/2 also matches through whitespace,
// typography, markdown and case differences inside the one slice; /1 is exact only. The span is
// always an exact range of the original source text.
func ResolveEvidence(w model.WindowRef, ev []ItemEvidence, read SliceReader, resolver string) (Resolution, error) {
	slices := make(map[string]model.WindowSlice, len(w.Slices))
	for _, s := range w.Slices {
		slices[s.Alias] = s
	}
	texts := map[string][]byte{}
	var res Resolution
	seen := map[model.SpanRef]bool{}
	for _, e := range ev {
		s, ok := slices[e.Alias]
		if !ok {
			res.Cause = firstCause(res.Cause, model.ReasonItemUnknownAlias)
			continue
		}
		text, cached := texts[e.Alias]
		if !cached {
			var err error
			text, err = read(s)
			if err != nil {
				if errors.Is(err, model.ErrConflict) {
					return Resolution{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
				}
				return Resolution{}, err
			}
			if len(text) != s.End-s.Start || !utf8.Valid(text) {
				return Resolution{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
			}
			texts[e.Alias] = text
		}
		first, last, cause := resolveQuote(text, e.Quote, resolver == model.ResolverVersion)
		if cause != "" {
			res.Cause = firstCause(res.Cause, cause)
			continue
		}
		ref := model.SpanRef{EventID: s.EventID, Revision: s.EventRevision, PartIndex: s.PartIndex,
			Start: s.Start + first, End: s.Start + last, PartSHA256: s.PartSHA256}
		// Extract must return the original source text at the range. Only the slice text is
		// at hand, so check the same span rebased to the slice against a one-part event made of it.
		rebased := model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: 0, Start: first, End: last}
		got, err := rebased.Extract([]model.Part{{Kind: "text", Text: string(text)}})
		if err != nil || got != string(text[first:last]) {
			return Resolution{}, fmt.Errorf("quote resolver: span extract mismatch: %w", model.ErrInvalid)
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		res.Refs = append(res.Refs, model.EvidenceRef{Span: &ref})
	}
	if res.Cause != "" {
		res.Refs = nil
	}
	return res, nil
}

func firstCause(cur, c model.ReasonCode) model.ReasonCode {
	if cur != "" {
		return cur
	}
	return c
}

// ---------------------------------------------------------------------------
// mapping (§2.3)

// MapParams is everything MapOutput needs besides the output itself.
type MapParams struct {
	SpaceID     string
	HomeContext string // the conversation context id, supplied by the service
	WorkKey     string
	Epoch       int64
	Window      model.WindowRef
	Read        SliceReader
	Resolver    string // pinned ResolverVersion of the extraction config
}

// MappedItem is one item after mapping. Member is nil for a rejected item.
type MappedItem struct {
	Verdict ItemVerdict
	Member  *model.PlanMember
	Norms   []TimeNorm
	Spans   []model.SpanRef
}

// Output states of a mapped output.
const (
	OutputEmpty       = "empty"        // items:[] -> empty_applied, not a failure
	OutputAllRejected = "all_rejected" // non-empty output, every item rejected: a hole
	OutputMapped      = "mapped"
)

// MappedOutput is the result of MapOutput: all item dispositions are final.
type MappedOutput struct {
	State string
	Items []MappedItem
	// Counts counts final reasons of rejected items and accepted-with-caveat notes;
	// EvidenceCauses counts the original code behind evidence_unresolved rejections.
	Counts         map[model.ReasonCode]int
	EvidenceCauses map[model.ReasonCode]int
}

// Members returns the planned writes in output order.
func (m MappedOutput) Members() []model.PlanMember {
	var out []model.PlanMember
	for _, it := range m.Items {
		if it.Member != nil {
			out = append(out, *it.Member)
		}
	}
	return out
}

// Rejected counts rejected items.
func (m MappedOutput) Rejected() int {
	n := 0
	for _, it := range m.Items {
		if it.Member == nil {
			n++
		}
	}
	return n
}

// MapOutput validates an output, resolves quotes and builds symbolic plan members (RFC-014
// §2.3). An *OutputError means zero writes for the window; a *model.StaleError means the
// source changed under the output. Everything else is per-item and lands in Counts.
func MapOutput(out ExtractionOutput, p MapParams) (MappedOutput, error) {
	if p.SpaceID == "" || p.WorkKey == "" || p.Epoch < 1 || p.Read == nil {
		return MappedOutput{}, fmt.Errorf("map output: space, work key, epoch and a slice reader are required: %w", model.ErrInvalid)
	}
	vo, err := out.Validate(p.Window)
	if err != nil {
		return MappedOutput{}, err
	}
	items := make([]MappedItem, len(out.Items))
	for i := range vo.Verdicts {
		v := &vo.Verdicts[i]
		items[i].Verdict = *v
		if v.Rejected {
			continue
		}
		res, err := ResolveEvidence(p.Window, v.Item.Evidence, p.Read, p.Resolver)
		if err != nil {
			return MappedOutput{}, err
		}
		if res.Cause != "" {
			v.reject(model.ReasonEvidenceUnresolved)
			v.Cause = res.Cause
			continue
		}
		w, norms, lang := buildWrite(*v, p, res.Refs)
		if err := w.Validate(); err != nil {
			v.reject(model.ReasonWriteValidateFailed)
			continue
		}
		if lang {
			v.Notes = append(v.Notes, model.ReasonLangDropped)
		}
		items[i].Norms = norms
		for _, e := range res.Refs {
			items[i].Spans = append(items[i].Spans, *e.Span)
		}
		items[i].Member = &model.PlanMember{
			Key:    model.MemberKey{WorkKey: p.WorkKey, Epoch: p.Epoch, Kind: model.MemberWrite, Local: v.LocalID},
			Write:  w,
			Status: model.PlanStatusActive,
		}
	}
	vo.propagateSupersedes(out.Items)
	// Validate-time notes (time downgrades) were recorded on the verdict copy before the loop;
	// keep the verdicts of the loop as the source of truth.
	idx := make(map[string]int, len(out.Items))
	for i, it := range out.Items {
		idx[it.LocalID] = i
		items[i].Verdict = vo.Verdicts[i]
		if vo.Verdicts[i].Rejected {
			items[i].Member, items[i].Norms, items[i].Spans = nil, nil, nil
		}
	}
	// Born-superseded predecessors: A is hidden only because an accepted B points at it.
	for i, it := range out.Items {
		if items[i].Member == nil || it.SupersedesHint == nil {
			continue
		}
		j := idx[*it.SupersedesHint]
		pred := items[j].Member // non-nil: predecessor rejection would have rejected this item
		items[i].Member.SupersedesKeys = []model.MemberKey{pred.Key}
		pred.Status, pred.Write.Status = model.PlanStatusSuperseded, model.StatusSuperseded
	}
	m := MappedOutput{Items: items, Counts: map[model.ReasonCode]int{}, EvidenceCauses: map[model.ReasonCode]int{}}
	accepted := 0
	for _, it := range items {
		v := it.Verdict
		if v.Rejected {
			m.Counts[v.Reason]++
			if v.Reason == model.ReasonEvidenceUnresolved && v.Cause != "" {
				m.EvidenceCauses[v.Cause]++
			}
			continue
		}
		accepted++
		for _, n := range v.Notes {
			m.Counts[n]++
		}
	}
	switch {
	case len(items) == 0:
		m.State = OutputEmpty
	case accepted == 0:
		m.State = OutputAllRejected
	default:
		m.State = OutputMapped
	}
	return m, nil
}

// buildWrite maps one accepted, resolved item to an (as yet active) symbolic BeliefWrite.
func buildWrite(v ItemVerdict, p MapParams, refs []model.EvidenceRef) (w model.BeliefWrite, norms []TimeNorm, langDropped bool) {
	it := v.Item
	w = model.BeliefWrite{
		SpaceID:    p.SpaceID,
		Statement:  it.Statement,
		RecordKind: it.RecordKind,
		Basis:      model.Basis(it.Basis),
		Status:     model.StatusActive,
		Evidence:   append([]model.EvidenceRef(nil), refs...),
		Reason:     fmt.Sprintf("extraction/1 work=%s epoch=%d item=%s", p.WorkKey, p.Epoch, it.LocalID),
	}
	if p.HomeContext != "" {
		w.HomeContexts = []string{p.HomeContext}
	}
	if it.Lang != nil {
		if model.ValidLang(*it.Lang) {
			w.StatementLang = *it.Lang
		} else {
			langDropped = true
		}
	}
	switch it.Actor {
	case "user":
		w.Attribution = model.AttributionUser
	case "assistant":
		w.Attribution = model.AttributionAssistant
	default: // other -> unknown; never forced to user
		w.Attribution = model.AttributionUnknown
	}
	if it.Scope.Kind == "global" {
		w.Scope = model.Scope{Global: true}
	} else if it.Scope.Note != nil {
		w.Scope = model.Scope{Note: *it.Scope.Note}
	}
	if r, err := NormalizeTime("occurred_at", it.OccurredAt, p.Window); err == nil {
		w.OccurredAt, w.OccurredAtPrecision = r.Time, r.Precision
		norms = append(norms, r.Norm)
	}
	if r, err := NormalizeTime("valid_from", it.ValidFrom, p.Window); err == nil {
		w.ValidFrom, w.ValidFromPrecision = r.Time, r.Precision
		norms = append(norms, r.Norm)
	}
	sort.SliceStable(norms, func(i, j int) bool { return norms[i].Field < norms[j].Field })
	return w, norms, langDropped
}
