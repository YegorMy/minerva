package model

import (
	"strings"
	"unicode/utf8"
)

// Draft and publish write complete snapshots. Retire only needs the revision coordinates.
type ProjectNoteWrite struct {
	SpaceID          string         `json:"space_id"`
	ContextID        string         `json:"context_id"`
	SessionID        string         `json:"session_id"`
	RequestID        string         `json:"request_id"`
	Action           string         `json:"action"`
	ID               string         `json:"id,omitempty"`
	ExpectedRevision int64          `json:"expected_revision,omitempty"`
	Topic            string         `json:"topic,omitempty"`
	Title            string         `json:"title,omitempty"`
	Body             string         `json:"body,omitempty"`
	Citations        []NoteCitation `json:"citations,omitempty"`
}

func requiredNoteField(s string, max int) bool {
	return strings.TrimSpace(s) != "" && validContextText(s, max)
}

func (r ProjectNoteWrite) Validate() error {
	if r.SpaceID == "" || r.ContextID == "" ||
		!requiredNoteField(r.SessionID, 256) || !requiredNoteField(r.RequestID, MaxRequestIDBytes) ||
		r.ExpectedRevision < 0 || (r.ID == "") != (r.ExpectedRevision == 0) {
		return ErrInvalid
	}
	if r.Action == "retire" {
		if r.ID == "" || r.Topic != "" || r.Title != "" || r.Body != "" || len(r.Citations) > 0 {
			return ErrInvalid
		}
		return nil
	}
	if r.Action != "draft" && r.Action != "publish" {
		return ErrInvalid
	}
	if !requiredNoteField(r.Title, 256) || !requiredNoteField(r.Topic, 256) ||
		strings.TrimSpace(r.Body) == "" || !utf8.ValidString(r.Body) || len(r.Body) > MaxStatementBytes {
		return ErrInvalid
	}
	if (r.Action == "publish") != (len(r.Citations) > 0) || len(r.Citations) > MaxEvidenceRefs {
		return ErrInvalid
	}
	for _, c := range r.Citations {
		if c.Span.ValidateShape() != nil || c.Quote == "" || len(c.Quote) != c.Span.End-c.Span.Start {
			return ErrInvalid
		}
	}
	return nil
}

type ProjectNoteLookup struct {
	SpaceID   string `json:"space_id"`
	ContextID string `json:"context_id,omitempty"` // required for the catalog, optional scope for a direct read
	ID        string `json:"id,omitempty"`
	Revision  int64  `json:"revision,omitempty"`
	Drafts    bool   `json:"drafts,omitempty"`
	Author    string `json:"author,omitempty"` // stable name (without agent: prefix)
	Topic     string `json:"topic,omitempty"`
	AfterID   string `json:"after_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type ProjectNoteEntry struct {
	ID         string `json:"id"`
	ContextID  string `json:"context_id"`
	Revision   int64  `json:"revision"`
	Author     string `json:"author"`
	State      string `json:"state"`
	Topic      string `json:"topic"`
	Title      string `json:"title"`
	RecordedAt string `json:"recorded_at"`
}
type ProjectNoteSource struct {
	Span        *SpanRef `json:"span,omitempty"`
	Role        string   `json:"role,omitempty"`
	Quote       string   `json:"quote,omitempty"` // resolved on read, never stored as a second copy
	Unavailable bool     `json:"unavailable,omitempty"`
}
type ProjectNote struct {
	ProjectNoteEntry
	Body    string              `json:"body,omitempty"`
	Sources []ProjectNoteSource `json:"sources,omitempty"`
}
type ProjectNotePage struct {
	Sections []ProjectNoteSection `json:"sections,omitempty"`
	Entries  []ProjectNoteEntry   `json:"entries,omitempty"`
	Note     *ProjectNote         `json:"note,omitempty"`
	Next     string               `json:"next,omitempty"`
}
type ProjectNoteReceipt struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Replayed bool   `json:"replayed,omitempty"`
}

type ProjectNoteSection struct {
	Topic string `json:"topic"`
	Count int    `json:"count"`
}

func (r ProjectNoteLookup) Validate() error {
	if r.SpaceID == "" || (r.ID == "" && r.ContextID == "") || r.Revision < 0 || r.Limit < 0 || r.Limit > 200 || (r.Author != "" && !ValidAgentName(r.Author)) || !validContextText(r.Topic, 256) {
		return ErrInvalid
	}
	if r.ID != "" {
		if r.Drafts || r.Topic != "" || r.Author != "" || r.AfterID != "" || r.Limit != 0 {
			return ErrInvalid
		}
	} else if r.Revision != 0 {
		return ErrInvalid
	}
	return nil
}
