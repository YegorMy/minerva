package model

import (
	"regexp"
	"strings"
	"time"
)

// An agent-authored note may belong to one project or to the space-wide memo.
type NoteDetails struct {
	Pinned       bool   `json:"pinned,omitempty"`
	SelfAssigned bool   `json:"self_assigned,omitempty"`
	SessionID    string `json:"session_id,omitempty"` // named writer's session for this revision
	RequestID    string `json:"request_id,omitempty"`

	Urgent   bool     `json:"urgent,omitempty"`
	TagIDs   []string `json:"tag_ids,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
	Due      string   `json:"due,omitempty"` // calendar date in the owner's time zone
}

func TaskKind(kind string) bool { return kind == RecordCommitment || kind == RecordPlan }

func (n NoteDetails) validate(w BeliefWrite) error {
	if n.SelfAssigned && (!TaskKind(w.RecordKind) || !namedAssignee(n.Assignee) || n.SessionID == "" || n.RequestID == "") {
		return ErrInvalid
	}
	if len(w.HomeContexts) > 1 || (len(w.HomeContexts) == 0 && (TaskKind(w.RecordKind) || (w.ID == "" && !n.Pinned))) {
		return ErrInvalid
	}
	unsupportedTask := TaskKind(w.RecordKind) && w.Basis == BasisUnsupported &&
		w.Attribution == AttributionAssistant
	if len(w.Evidence) == 0 && !unsupportedTask {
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
		if n.Pinned {
			return ErrPinTask
		}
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

var agentName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// ValidAgentName checks the stable local name supplied by the MCP host.
func ValidAgentName(name string) bool { return agentName.MatchString(name) }

func namedAssignee(assignee string) bool {
	name, ok := strings.CutPrefix(assignee, "agent:")
	return ok && ValidAgentName(name)
}

func validTaskAssignee(assignee string) bool {
	other, ok := strings.CutPrefix(assignee, "other:")
	return assignee == "owner" || assignee == "agent" || namedAssignee(assignee) || (ok && strings.TrimSpace(other) != "" && validContextText(other, 256))
}

type NoteCitation struct {
	Span  SpanRef `json:"span"`
	Quote string  `json:"quote"`
}

// NoteTurnSource quotes the owner message addressed by the host's current turn file.
type NoteTurnSource struct {
	Kind  string `json:"kind"`
	Quote string `json:"quote"`
}

type AgentNoteWrite struct {
	PlacementSource  *TaskSourceChoice     `json:"placement_source,omitempty"`
	Source           *NoteTurnSource       `json:"source,omitempty"`
	Pinned           *bool                 `json:"pinned,omitempty"`
	PinBudget        int                   `json:"-"` // configured by the MCP host
	TransitionSource *TaskSourceChoice     `json:"transition_source,omitempty"`
	Decision         *TaskDecisionLocation `json:"-"` // trusted host input
	OwnerEventID     string                `json:"-"` // trusted host input
	RelatedAdd       []string              `json:"related_add,omitempty"`
	RelatedRemove    []string              `json:"related_remove,omitempty"`
	Urgent           *bool                 `json:"urgent,omitempty"`
	TagIDs           *[]string             `json:"tag_ids,omitempty"`
	Action           string                `json:"action"`
	SpaceID          string                `json:"space_id"`
	ContextID        string                `json:"context_id,omitempty"`
	SessionID        string                `json:"session_id"`
	RequestID        string                `json:"request_id"`
	ID               string                `json:"id,omitempty"`
	ExpectedRevision int64                 `json:"expected_revision,omitempty"`
	Statement        string                `json:"statement,omitempty"`
	RecordKind       string                `json:"record_kind,omitempty"`
	Assignee         string                `json:"assignee,omitempty"`
	Due              *string               `json:"due,omitempty"` // omitted on update preserves the date; empty clears it
	Reason           string                `json:"reason,omitempty"`
	Citations        []NoteCitation        `json:"citations,omitempty"`
}

// Normalize keeps set-valued fields stable across accepted request retries.
func (r AgentNoteWrite) Normalize() AgentNoteWrite {
	if r.TagIDs != nil {
		ids := sortedIDs(*r.TagIDs)
		r.TagIDs = &ids
	}
	r.RelatedAdd = sortedIDs(r.RelatedAdd)
	r.RelatedRemove = sortedIDs(r.RelatedRemove)
	return r
}
