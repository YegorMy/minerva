package model

import (
	"strings"
	"time"
)

// An agent-authored note belongs to a single named owner context via HomeContexts.
type NoteDetails struct {
	Urgent   bool     `json:"urgent,omitempty"`
	TagIDs   []string `json:"tag_ids,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
	Due      string   `json:"due,omitempty"` // calendar date in the owner's time zone
}

func TaskKind(kind string) bool { return kind == RecordCommitment || kind == RecordPlan }

func (n NoteDetails) validate(w BeliefWrite) error {
	if len(w.HomeContexts) != 1 || len(w.Evidence) == 0 {
		return ErrInvalid
	}
	for _, e := range w.Evidence {
		if e.Span == nil {
			return ErrInvalid
		}
	}
	if !TaskKind(w.RecordKind) {
		if n.Urgent || len(n.TagIDs) != 0 {
			return ErrTaskFields
		}
		if n.Assignee != "" || n.Due != "" || w.Status == StatusCompleted {
			return ErrInvalid
		}
	} else {
		if !validTaskAssignee(n.Assignee) {
			return ErrInvalid
		}
		if n.Due != "" {
			if _, err := time.Parse(time.DateOnly, n.Due); err != nil {
				return ErrInvalid
			}
		}
	}
	if (w.Status == StatusCompleted || w.Status == StatusArchived) && strings.TrimSpace(w.Reason) == "" {
		return ErrInvalid
	}
	return nil
}

func validTaskAssignee(assignee string) bool {
	other, ok := strings.CutPrefix(assignee, "other:")
	return assignee == "owner" || assignee == "agent" || (ok && strings.TrimSpace(other) != "" && validContextText(other, 256))
}

type NoteCitation struct {
	Span  SpanRef `json:"span"`
	Quote string  `json:"quote"`
}

type AgentNoteWrite struct {
	RelatedAdd       []string       `json:"related_add,omitempty"`
	RelatedRemove    []string       `json:"related_remove,omitempty"`
	Urgent           *bool          `json:"urgent,omitempty"`
	TagIDs           *[]string      `json:"tag_ids,omitempty"`
	Action           string         `json:"action"`
	SpaceID          string         `json:"space_id"`
	ContextID        string         `json:"context_id"`
	SessionID        string         `json:"session_id"`
	RequestID        string         `json:"request_id"`
	ID               string         `json:"id,omitempty"`
	ExpectedRevision int64          `json:"expected_revision,omitempty"`
	Statement        string         `json:"statement,omitempty"`
	RecordKind       string         `json:"record_kind,omitempty"`
	Assignee         string         `json:"assignee,omitempty"`
	Due              *string        `json:"due,omitempty"` // omitted on update preserves the date; empty clears it
	Reason           string         `json:"reason,omitempty"`
	Citations        []NoteCitation `json:"citations"`
}
