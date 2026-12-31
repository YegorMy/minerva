package model

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Draft and publish write complete snapshots. Edit changes exact text in the current
// snapshot. Retire and restore only need the revision coordinates.
type ProjectNoteWrite struct {
	PlacementSource  *TaskSourceChoice `json:"placement_source,omitempty"`
	SpaceID          string            `json:"space_id"`
	ContextID        string            `json:"context_id"`
	SessionID        string            `json:"session_id"`
	RequestID        string            `json:"request_id"`
	Action           string            `json:"action"`
	ID               string            `json:"id,omitempty"`
	ExpectedRevision int64             `json:"expected_revision,omitempty"`
	Topic            string            `json:"topic,omitempty"`
	Title            string            `json:"title,omitempty"`
	Body             string            `json:"body,omitempty"`
	Citations        []NoteCitation    `json:"citations,omitempty"`
	Edits            []ProjectNoteEdit `json:"edits,omitempty"`
}

// Old is the exact current note text and occurs once in it; an empty New deletes it.
type ProjectNoteEdit struct {
	Old string `json:"old"`
	New string `json:"new"`
}

func requiredNoteField(s string, max int) bool {
	return strings.TrimSpace(s) != "" && validContextText(s, max)
}

var ErrProjectNoteQuote = InvalidField("quote must exactly match the text selected by the citation span")

var ErrProjectNoteBody = &taskRule{ErrInvalid, "body requires nonblank UTF-8 text of at most 65536 bytes"}

// CheckProjectNoteBody accepts the text a saved card may hold.
func CheckProjectNoteBody(body string) error {
	if strings.TrimSpace(body) == "" || !utf8.ValidString(body) || len(body) > MaxStatementBytes {
		return ErrProjectNoteBody
	}
	return nil
}

// ApplyProjectNoteEdits applies the edits in order; each old must occur exactly once in the text it meets.
func ApplyProjectNoteEdits(body string, edits []ProjectNoteEdit) (string, error) {
	for i, e := range edits {
		first := strings.Index(body, e.Old)
		if first < 0 {
			return "", InvalidField(fieldRuleText(fmt.Sprintf("edits[%d].old is not in the note; copy it exactly from project_note_read", i)))
		}
		// Search from the next byte so overlapping occurrences count too.
		if strings.Contains(body[first+1:], e.Old) {
			return "", InvalidField(fieldRuleText(fmt.Sprintf("edits[%d].old occurs more than once; include more surrounding text", i)))
		}
		body = body[:first] + e.New + body[first+len(e.Old):]
	}
	return body, nil
}

func (r ProjectNoteWrite) validateEdit() error {
	switch {
	case r.ID == "" || r.ExpectedRevision == 0:
		return &taskRule{ErrInvalid, "edit requires id and expected_revision"}
	case r.Body != "" || len(r.Citations) > 0:
		return &taskRule{ErrInvalid, "edit omits body and citations; pass edits, and title or topic only when changing them"}
	case len(r.Edits) == 0 && r.Title == "" && r.Topic == "":
		return &taskRule{ErrInvalid, "edit requires edits, title or topic"}
	case r.Title != "" && !requiredNoteField(r.Title, 256):
		return &taskRule{ErrInvalid, "title requires visible text within 256 UTF-8 bytes without control characters"}
	case r.Topic != "" && !requiredNoteField(r.Topic, 256):
		return &taskRule{ErrInvalid, "topic requires visible text within 256 UTF-8 bytes without control characters"}
	}
	for i, e := range r.Edits {
		if e.Old == "" {
			return InvalidField(fieldRuleText(fmt.Sprintf("edits[%d].old must not be empty", i)))
		}
	}
	return nil
}

func (r ProjectNoteWrite) Validate() error {
	switch {
	case r.SpaceID == "":
		return ErrReadSpace
	case r.ContextID == "":
		return &taskRule{ErrInvalid, "context_id is required; use context_find to look up the project"}
	case !requiredNoteField(r.SessionID, 256):
		return &taskRule{ErrInvalid, "session_id requires visible text within 256 UTF-8 bytes without control characters"}
	case !requiredNoteField(r.RequestID, MaxRequestIDBytes):
		return &taskRule{ErrInvalid, "request_id requires visible text within 256 UTF-8 bytes without control characters"}
	case r.ExpectedRevision < 0 || (r.ID == "") != (r.ExpectedRevision == 0):
		return &taskRule{ErrInvalid, "to create, omit id and expected_revision; to edit, pass id and a positive expected_revision"}
	}
	if r.PlacementSource != nil {
		if r.ID != "" {
			return InvalidField("placement_source applies only when creating a project note")
		}
		if err := ValidatePlacementSource(r.PlacementSource); err != nil {
			return err
		}
	}
	if r.Action == "edit" {
		return r.validateEdit()
	}
	if len(r.Edits) > 0 {
		return &taskRule{ErrInvalid, "edits apply only to action=edit"}
	}
	if r.Action == "retire" || r.Action == "restore" {
		if r.ID == "" || r.Topic != "" || r.Title != "" || r.Body != "" || len(r.Citations) > 0 {
			return &taskRule{ErrInvalid, r.Action + " requires id and expected_revision; omit topic, title, body and citations"}
		}
		return nil
	}
	switch {
	case r.Action != "draft" && r.Action != "publish":
		return &taskRule{ErrInvalid, "action must be draft, publish, edit, retire or restore"}
	case !requiredNoteField(r.Title, 256):
		return &taskRule{ErrInvalid, "title requires visible text within 256 UTF-8 bytes without control characters"}
	case !requiredNoteField(r.Topic, 256):
		return &taskRule{ErrInvalid, "topic requires visible text within 256 UTF-8 bytes without control characters"}
	case CheckProjectNoteBody(r.Body) != nil:
		return ErrProjectNoteBody
	case r.Action == "draft" && len(r.Citations) > 0:
		return &taskRule{ErrInvalid, "omit citations when saving a draft"}
	case r.Action == "publish" && (len(r.Citations) == 0 || len(r.Citations) > MaxEvidenceRefs):
		return &taskRule{ErrInvalid, "publish requires 1 to 64 citations with exact quotations"}
	}
	for _, c := range r.Citations {
		if c.Span.ValidateShape() != nil {
			return &taskRule{ErrInvalid, "each citation needs span.event_id, a positive revision, a nonnegative part_index and UTF-8 byte offsets with 0 <= utf8_start < utf8_end"}
		}
		if c.Quote == "" || len(c.Quote) != c.Span.End-c.Span.Start {
			return ErrProjectNoteQuote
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
	Retired   bool   `json:"retired,omitempty"`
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
	switch {
	case r.SpaceID == "":
		return ErrReadSpace
	case r.ID == "" && r.ContextID == "":
		return &taskRule{ErrInvalid, "pass context_id from context_find to list notes, or id from the catalog to open a note"}
	case r.Revision < 0:
		return &taskRule{ErrInvalid, "revision must be positive to read a saved version; omit it or use 0 for the latest"}
	case r.Limit < 0 || r.Limit > 200:
		return &taskRule{ErrInvalid, "catalog limit must be 0 to 200 (0 or omitted uses 50)"}
	case r.Author != "" && !ValidAgentName(r.Author):
		return &taskRule{ErrInvalid, "author is a bare agent name: start with a lowercase letter, then use lowercase letters, digits, underscores or hyphens; maximum 64 characters"}
	case !validContextText(r.Topic, 256):
		return &taskRule{ErrInvalid, "topic must be at most 256 UTF-8 bytes without control characters"}
	case r.Drafts && r.Retired:
		return &taskRule{ErrInvalid, "pass drafts or retired, not both"}
	case r.ID != "" && (r.Drafts || r.Retired || r.Topic != "" || r.Author != "" || r.AfterID != "" || r.Limit != 0):
		return &taskRule{ErrInvalid, "to open a note (including your own draft or archived note), pass id and optional revision or context_id; omit drafts, retired, topic, author, after_id and limit"}
	case r.ID == "" && r.Revision != 0:
		return &taskRule{ErrInvalid, "revision requires a note id; omit revision when listing a context"}
	}
	return nil
}
