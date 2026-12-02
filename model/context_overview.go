package model

const MaxContextOverviewLimit = 50

var (
	ErrReadSpace        = &taskRule{ErrInvalid, "space_id is required"}
	ErrReadTimeZone     = &taskRule{ErrInvalid, "time_zone must be an IANA time zone name, for example Europe/London"}
	ErrOverviewSession  = &taskRule{ErrInvalid, "use provider aluna, claude, codex or chatgpt with origin and native session_id. Omit conversation_id when using these fields"}
	ErrOverviewLimit    = &taskRule{ErrInvalid, "limit must be 0 to 50 per section (0 or omitted uses 8)"}
	ErrOverviewTag      = &taskRule{ErrInvalid, "use tag_id only with context_id or name. Omit conversation_id, evidence, provider, origin, session_id and directory"}
	ErrOverviewSelector = &taskRule{ErrInvalid, "when using name or context_id, omit conversation_id, evidence and provider session fields"}
	ErrOverviewBackend  = &taskRule{ErrInvalid, "context_overview requires a store that supports owner contexts"}
)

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
