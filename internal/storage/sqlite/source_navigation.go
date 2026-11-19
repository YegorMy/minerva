package sqlite

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"aluna/minerva/model"
	"aluna/minerva/policy"
	sqliteDriver "modernc.org/sqlite"
)

// Called under Store.mu. Resolve provenance without materializing its quotes.
// An unusable anchor is an error, never an unscoped search.
func (s *Store) sourceScope(ctx context.Context, auth model.Auth, space string, scope model.SourceScope) ([]string, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	conversation := func(id string) error {
		c, err := loadConvRow(ctx, s.db, id)
		if err != nil {
			if err == model.ErrNotFound {
				return missingFor(auth)
			}
			return err
		}
		if c.Space != space {
			return model.ErrDenied
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			return err
		}
		if c.Deleted {
			return model.ErrDeleted
		}
		seen[id] = true
		return nil
	}
	event := func(id string, revision int64) error {
		sp, current, err := s.checkEvent(ctx, auth, id)
		if err != nil {
			return err
		}
		if sp != space {
			return model.ErrDenied
		}
		if revision != 0 && current != revision {
			return model.ErrConflict
		}
		var conv string
		if err := s.db.QueryRowContext(ctx, "SELECT conversation_id FROM events WHERE id=?", id).Scan(&conv); err != nil {
			return err
		}
		return conversation(conv)
	}
	if scope.ConversationID != "" {
		if err := conversation(scope.ConversationID); err != nil {
			return nil, err
		}
	}
	if scope.Source != nil {
		if err := event(scope.Source.EventID, scope.Source.Revision); err != nil {
			return nil, err
		}
	}
	if scope.Memory != nil {
		a, err := s.protectRef(ctx, s.db, auth, *scope.Memory, space)
		if err != nil {
			return nil, err
		}
		if a.blocked() {
			return nil, model.ErrConflict
		}
		plan, err := buildEvidencePlan(ctx, s.db, *scope.Memory, model.MaxEvidenceDepth)
		if err != nil {
			return nil, err
		}
		if plan.depthLimited {
			return nil, model.ErrConflict
		}
		events := map[string]bool{}
		for _, item := range plan.items {
			if item.ev == nil {
				continue
			}
			id := keyOf(*item.ev).event
			if events[id] {
				continue
			}
			events[id] = true
			if err := event(id, 0); err != nil {
				return nil, err
			}
		}
		if len(seen) == 0 {
			return nil, model.ErrNotFound
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// These predicates are applied before the source scan limit, in both operations.
func sourceRestrictions(conversations []string, scope model.SourceScope, provider, role string) (string, []any) {
	var where string
	var args []any
	if len(conversations) > 0 {
		b, _ := json.Marshal(conversations)
		where += " AND c.id IN (SELECT value FROM json_each(?))"
		args = append(args, string(b))
	}
	if provider != "" {
		where += " AND c.provider=?"
		args = append(args, provider)
	}
	if role != "" {
		where += " AND json_extract(r.body,'$.role')=?"
		args = append(args, role)
	}
	if p := strings.TrimRight(scope.WorkspacePrefix, "/"); scope.WorkspacePrefix != "" {
		const cwd = "json_extract(cw.workspace,'$.cwd')"
		if p == "" {
			where += " AND substr(" + cwd + ",1,1)='/'"
		} else {
			where += " AND (" + cwd + "=? OR substr(" + cwd + ",1,length(?)+1)=?||'/')"
			args = append(args, p, p, p)
		}
	}
	return where, args
}

// A source day is a calendar day in the request's fixed UTC offset; it is never
// emitted as an invented instant. Bounds and not_after are not event times.
func sourceLocation(from, until *time.Time) *time.Location {
	var t *time.Time
	if from != nil {
		t = from
	} else {
		t = until
	}
	if t == nil {
		return time.UTC
	}
	_, offset := t.Zone()
	return time.FixedZone("", offset)
}

func sourceInterval(e model.Event, loc *time.Location) (time.Time, time.Time, bool) {
	if e.OccurredAt != nil {
		return *e.OccurredAt, *e.OccurredAt, true
	}
	if e.SourceTime == nil {
		return time.Time{}, time.Time{}, false
	}
	switch e.SourceTime.Precision {
	case model.SourceTimeDay:
		t, err := time.ParseInLocation("2006-01-02", e.SourceTime.At, loc)
		return t, t.AddDate(0, 0, 1), err == nil
	case model.SourceTimeInstant:
		t, err := time.Parse(time.RFC3339Nano, e.SourceTime.At)
		return t, t, err == nil
	}
	return time.Time{}, time.Time{}, false
}

func sourceInRange(e model.Event, from, until *time.Time) bool {
	if from == nil && until == nil {
		return true
	}
	start, end, ok := sourceInterval(e, sourceLocation(from, until))
	if !ok {
		return false
	}
	if until != nil && !start.Before(*until) {
		return false
	}
	if from == nil {
		return true
	}
	if end.Equal(start) {
		return !start.Before(*from)
	}
	return end.After(*from)
}

// SQLite's date functions round fractional seconds. Sort exact UTC instants
// before applying the candidate limit, including values with a source offset.
func init() {
	sqliteDriver.MustRegisterDeterministicScalarFunction("minerva_source_order_key", 1, func(_ *sqliteDriver.FunctionContext, args []driver.Value) (driver.Value, error) {
		stamp, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		t, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return nil, nil
		}
		return t.UTC().Format("2006-01-02T15:04:05.000000000"), nil
	})
}

func sourceStampSQL(from, until *time.Time) string {
	_, offset := time.Now().In(sourceLocation(from, until)).Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	zone := fmt.Sprintf("%s%02d:%02d", sign, offset/3600, offset%3600/60)
	return "COALESCE(json_extract(r.body,'$.occurred_at'),CASE WHEN json_extract(r.body,'$.source_time.precision')='instant' THEN json_extract(r.body,'$.source_time.at') WHEN json_extract(r.body,'$.source_time.precision')='day' THEN json_extract(r.body,'$.source_time.at')||'T00:00:00" + zone + "' END)"
}

// SQL widens the coarse time window to leave the exact range check to Go.
func sourceTimeSQL(from, until *time.Time) (string, string, []any) {
	expr := "julianday(" + sourceStampSQL(from, until) + ")"
	day := "json_extract(r.body,'$.occurred_at') IS NULL AND json_extract(r.body,'$.source_time.precision')='day'"
	where := ""
	var args []any
	if from != nil {
		where += " AND (" + expr + ">=julianday(?) OR ((" + day + ") AND " + expr + "+1>julianday(?)))"
		v := from.Add(-time.Millisecond).Format(time.RFC3339Nano)
		args = append(args, v, v)
	}
	if until != nil {
		where += " AND " + expr + "<=julianday(?)"
		args = append(args, until.Add(time.Millisecond).Format(time.RFC3339Nano))
	}
	return expr, where, args
}

func (s *Store) navigationEvent(ctx context.Context, auth model.Auth, ref model.SourceRef) (model.Event, error) {
	_, head, err := s.checkEvent(ctx, auth, ref.EventID)
	if err != nil {
		return model.Event{}, err
	}
	if head != ref.Revision {
		return model.Event{}, model.ErrConflict
	}
	var body []byte
	if err := s.db.QueryRowContext(ctx, "SELECT body FROM event_revisions WHERE event_id=? AND revision=?", ref.EventID, ref.Revision).Scan(&body); err != nil {
		return model.Event{}, err
	}
	var e model.Event
	if err := json.Unmarshal(body, &e); err != nil {
		return e, err
	}
	e.Revision = ref.Revision
	return e, nil
}

func appendSourceMessage(page *model.SourcePage, e model.Event, remaining *int) {
	m := sourceMessage(e)
	for i, p := range e.Parts {
		if p.Text == "" {
			continue
		}
		n := len(p.Text)
		if n > *remaining {
			n = *remaining
			for n > 0 && !utf8.RuneStart(p.Text[n]) {
				n--
			}
			m.Truncated = true
		}
		if n > 0 {
			m.Parts = append(m.Parts, sourceText(e, i, 0, n))
			*remaining -= n
		}
		if m.Truncated {
			page.Truncated = true
			page.TruncationReason = "bytes"
			break
		}
	}
	page.Items = append(page.Items, m)
}

func sourceMessage(e model.Event) model.SourceMessage {
	return model.SourceMessage{Ref: model.SourceRef{EventID: e.ID, Revision: e.Revision}, ConversationID: e.ConversationID, Role: e.Role, Kind: e.Kind, OccurredAt: e.OccurredAt, SourceTime: e.SourceTime, Parts: []model.SourceText{}, TotalParts: len(e.Parts)}
}

func sourceText(e model.Event, part, start, end int) model.SourceText {
	return model.SourceText{Ref: model.SpanRef{EventID: e.ID, Revision: e.Revision, PartIndex: part, Start: start, End: end}, Text: e.Parts[part].Text[start:end], TotalBytes: len(e.Parts[part].Text)}
}

// Small messages are opened in full. For a large message, keep the cited part
// first and center its bounded window on the citation, not on byte zero.
func appendAnchoredMessage(page *model.SourcePage, e model.Event, span *model.SpanRef, remaining *int) {
	if span == nil {
		appendSourceMessage(page, e, remaining)
		return
	}
	total := 0
	for _, p := range e.Parts {
		total += len(p.Text)
	}
	if total <= *remaining {
		appendSourceMessage(page, e, remaining)
		return
	}
	m := sourceMessage(e)
	m.Truncated = true
	text := e.Parts[span.PartIndex].Text
	start, end := 0, len(text)
	if end > *remaining {
		start = span.Start
		if spare := *remaining - (span.End - span.Start); spare >= 0 {
			start -= spare / 2
		}
		if start < 0 {
			start = 0
		}
		end = start + *remaining
		if end > len(text) {
			end = len(text)
			start = end - *remaining
		}
		for start < end && !utf8.RuneStart(text[start]) {
			start++
		}
		for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
	}
	if end > start {
		m.Parts = append(m.Parts, sourceText(e, span.PartIndex, start, end))
		*remaining -= end - start
	}
	for i, p := range e.Parts {
		if i == span.PartIndex || p.Text == "" || *remaining == 0 {
			continue
		}
		n := len(p.Text)
		if n > *remaining {
			n = *remaining
			for n > 0 && !utf8.RuneStart(p.Text[n]) {
				n--
			}
		}
		if n > 0 {
			m.Parts = append(m.Parts, sourceText(e, i, 0, n))
			*remaining -= n
		}
	}
	sort.Slice(m.Parts, func(i, j int) bool { return m.Parts[i].Ref.PartIndex < m.Parts[j].Ref.PartIndex })
	page.Items = append(page.Items, m)
	page.Truncated = true
	page.TruncationReason = "bytes"
}

// FTS offsets refer to searchable(e), which concatenates indexed text parts.
// Translate the first marked match back into an exact part span and excerpt.
func sourceMatchSpan(e model.Event, marked string) (*model.SpanRef, string) {
	original := searchable(e)
	const begin, end = "\x01", "\x02"
	start := strings.Index(marked, begin)
	if start < 0 || strings.ContainsAny(original, begin+end) || strings.ReplaceAll(strings.ReplaceAll(marked, begin, ""), end, "") != original {
		return nil, original
	}
	pos := 0
	for i, p := range e.Parts {
		if !model.IndexablePartKind(p.Kind) {
			continue
		}
		if start >= pos && start < pos+len(p.Text) {
			at := start - pos
			lo := at - 600
			if lo < 0 {
				lo = 0
			}
			hi := lo + 1200
			if hi > len(p.Text) {
				hi = len(p.Text)
			}
			for lo < hi && !utf8.RuneStart(p.Text[lo]) {
				lo++
			}
			for hi > lo && hi < len(p.Text) && !utf8.RuneStart(p.Text[hi]) {
				hi--
			}
			ref := &model.SpanRef{EventID: e.ID, Revision: e.Revision, PartIndex: i, Start: lo, End: hi}
			return ref, p.Text[lo:hi]
		}
		pos += len(p.Text) + 1
	}
	return nil, original
}
