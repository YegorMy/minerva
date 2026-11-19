package model

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"
)

// RFC-014 P2.2a: the wire input of one extraction call (the frozen e1-opus-input-format/1 JSON).
// Rendering is a pure function of source-derived metadata and text, so the storage layer can
// re-render a captured window from authorized source slices and require byte equality, and
// extraction/segment cuts windows with the very same encoder.

// WireEvent is one event in the wire input (user message).
type WireEvent struct {
	EventID string  `json:"event_id"`
	Role    string  `json:"role"`
	Speaker *string `json:"speaker"`
	Time    *string `json:"time"`
	Text    string  `json:"text"`
}

// WireConversation is the user message of one extraction call, fields in this order.
type WireConversation struct {
	ConversationID string      `json:"conversation_id"`
	ContextID      string      `json:"context_id"`
	Events         []WireEvent `json:"events"`
}

// CanonicalWireJSON encodes v as compact JSON without HTML escaping and without a trailing LF.
func CanonicalWireJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// RenderWire serialises the conversation with encoding/json, no HTML escaping, no trailing LF,
// and an empty (not null) event list.
func RenderWire(c WireConversation) ([]byte, error) {
	if c.Events == nil {
		c.Events = []WireEvent{}
	}
	return CanonicalWireJSON(c)
}

// WireAlias is the wire event_id of a whole part ("<event>#<revision>/<part>") or of a slice of
// it ("...@<start>-<end>", byte offsets into the whole part).
func WireAlias(eventID string, revision int64, part int, sliced bool, start, end int) string {
	a := eventID + "#" + strconv.FormatInt(revision, 10) + "/" + strconv.Itoa(part)
	if sliced {
		a += "@" + strconv.Itoa(start) + "-" + strconv.Itoa(end)
	}
	return a
}

// WireTime renders an event time for the wire: UTC, RFC 3339 with nanoseconds; nil stays nil.
func WireTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// SourceTime is the time a source states for an event. Precision "instant": At is RFC 3339.
// Precision "day": At is a calendar date YYYY-MM-DD as written, with no zone and no time of day.
// Source names where it came from (source_record, write_event, frontmatter_created, ...).
type SourceTime struct {
	At        string `json:"at"`
	Precision string `json:"precision"`
	Source    string `json:"source"`
}

const (
	SourceTimeInstant = "instant"
	SourceTimeDay     = "day"
	// SourceTimeNotAfter: At is an RFC 3339 upper bound ("written no later than"), never an event
	// time. Sources: file_mtime | git_commit.
	SourceTimeNotAfter = "not_after"
)

// Validate checks shape: known precision, parseable At, non-empty Source.
func (s SourceTime) Validate() error {
	if s.Source == "" {
		return invalid("source time: empty source")
	}
	switch s.Precision {
	case SourceTimeInstant:
		if _, err := time.Parse(time.RFC3339Nano, s.At); err != nil {
			return invalid("source time: bad instant")
		}
	case SourceTimeDay:
		if d, err := time.Parse("2006-01-02", s.At); err != nil || d.Format("2006-01-02") != s.At {
			return invalid("source time: bad day")
		}
	case SourceTimeNotAfter:
		if _, err := time.Parse(time.RFC3339Nano, s.At); err != nil {
			return invalid("source time: bad bound")
		}
		if s.Source != "file_mtime" && s.Source != "git_commit" {
			return invalid("source time: bad bound source")
		}
	default:
		return invalid("source time: unknown precision")
	}
	return nil
}

// Day reports a day-precision source time.
func (s *SourceTime) Day() bool { return s != nil && s.Precision == SourceTimeDay }

// NotAfter reports a not_after bound.
func (s *SourceTime) NotAfter() bool { return s != nil && s.Precision == SourceTimeNotAfter }

// DayTime is the day as 00:00:00Z. It is a calendar-day carrier, never an instant.
func (s *SourceTime) DayTime() (time.Time, bool) {
	if !s.Day() {
		return time.Time{}, false
	}
	d, err := time.Parse("2006-01-02", s.At)
	return d, err == nil
}

// StartOfSourceDay returns the first instant of a civil date in loc. If a
// clock change skips local midnight, the day starts at the transition.
func StartOfSourceDay(date time.Time, loc *time.Location) time.Time {
	y, m, d := date.Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	// Approach midnight with the preceding offset so a repeated midnight
	// selects its first occurrence. A skipped midnight begins at the jump.
	before := midnight.Add(-24 * time.Hour).In(loc)
	_, offset := before.Zone()
	first := midnight.Add(-time.Duration(offset) * time.Second).In(loc)
	_, transition := before.ZoneBounds()
	if transition.IsZero() || transition.After(first) {
		return first
	}
	_, offset = transition.Zone()
	first = midnight.Add(-time.Duration(offset) * time.Second).In(loc)
	if first.Before(transition) {
		return transition
	}
	return first
}

// InstantSourceTime builds the instant source time of t.
func InstantSourceTime(t time.Time, source string) *SourceTime {
	return &SourceTime{At: t.UTC().Format(time.RFC3339Nano), Precision: SourceTimeInstant, Source: source}
}

// WireEventTime renders an event time for the wire: a day source time as its date, a not_after
// bound as "≤" + RFC 3339, else WireTime.
func WireEventTime(occurred *time.Time, st *SourceTime) *string {
	if st.NotAfter() {
		s := "≤" + st.At
		return &s
	}
	if st.Day() {
		s := st.At
		return &s
	}
	return WireTime(occurred)
}

// CheckEventTime enforces the invariant between OccurredAt and SourceTime: an instant SourceTime
// equals OccurredAt, a day or not_after SourceTime leaves OccurredAt nil, and nil SourceTime is unconstrained.
func CheckEventTime(occurred *time.Time, st *SourceTime) error {
	if st == nil {
		return nil
	}
	if err := st.Validate(); err != nil {
		return err
	}
	if st.Day() || st.NotAfter() {
		if occurred != nil {
			return invalid("source time: day or bound precision with an instant occurred_at")
		}
		return nil
	}
	t, _ := time.Parse(time.RFC3339Nano, st.At)
	if occurred == nil || !occurred.Equal(t) {
		return invalid("source time: instant differs from occurred_at")
	}
	return nil
}
