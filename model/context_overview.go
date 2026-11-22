package model

type ContextOverviewRequest struct {
	TagID          string     `json:"tag_id,omitempty"`
	SpaceID        string     `json:"space_id"`
	ContextID      string     `json:"context_id,omitempty"`
	Name           string     `json:"name,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	Evidence       *SourceRef `json:"evidence,omitempty"`
	Provider       string     `json:"provider,omitempty"`
	Origin         string     `json:"origin,omitempty"`
	SessionID      string     `json:"session_id,omitempty"`
	Directory      string     `json:"directory,omitempty"` // optional name hints if the session has no marks
	TimeZone       string     `json:"time_zone,omitempty"`
	Limit          int        `json:"limit,omitempty"` // per section of each context
}

type ContextOverview struct {
	Status         string           `json:"status"`
	ConversationID string           `json:"conversation_id,omitempty"`
	Contexts       []ContextSection `json:"contexts"`
	Candidates     []string         `json:"candidate_names,omitempty"`
}

type ContextSection struct {
	Context      OwnerContext         `json:"context"`
	OpenTasks    []ContextNotePointer `json:"open_tasks"`
	OverdueTasks []ContextNotePointer `json:"overdue_tasks"`
	Decisions    []ContextNotePointer `json:"recent_decisions"`
	Notes        []ContextNotePointer `json:"recent_notes,omitempty"`
	HasMore      bool                 `json:"has_more,omitempty"`
}
type ContextNotePointer struct {
	TaskStatus      TaskStatus    `json:"task_status,omitempty"`
	TransitionCount int64         `json:"transition_count,omitempty"`
	SelfAssigned    bool          `json:"self_assigned,omitempty"`
	Related         []RelatedTask `json:"related,omitempty"`
	Urgent          bool          `json:"urgent,omitempty"`
	Tags            []TaskTag     `json:"tags,omitempty"`
	Ref             MemoryRef     `json:"ref"`
	Kind            string        `json:"record_kind"`
	Statement       string        `json:"statement"`
	Assignee        string        `json:"assignee,omitempty"`
	Due             string        `json:"due,omitempty"`
	Source          SpanRef       `json:"source,omitzero"`
}

// JournalEventLookup names a record with the identifiers written by the Aluna harness.
type JournalEventLookup struct {
	SpaceID   string `json:"space_id"`
	Origin    string `json:"origin"`
	SessionID string `json:"session_id"`
	EventID   string `json:"event_id"`
}
