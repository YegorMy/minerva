package model

// An owner mark associates a context with a whole conversation or one exact message.
// Sleep consumers receive source coordinates, without agent-authored descriptions.
type OwnerMark struct {
	ID             string    `json:"id"`
	Revision       int64     `json:"revision"`
	ContextID      string    `json:"context_id"`
	ConversationID string    `json:"conversation_id"`
	Scope          string    `json:"scope"`
	Evidence       SourceRef `json:"evidence"`
	Active         bool      `json:"active"`
	Author         string    `json:"author"`
	RecordedAt     string    `json:"recorded_at"`
}

type MarkWrite struct {
	SpaceID           string     `json:"space_id"`
	Action            string     `json:"action"` // attach or remove
	ContextID         string     `json:"context_id,omitempty"`
	Evidence          *SourceRef `json:"evidence,omitempty"`
	Scope             string     `json:"scope,omitempty"`
	OwnConversationID string     `json:"own_conversation_id,omitempty"`
	SessionID         string     `json:"session_id"` // attribution for the local MCP writer
	MarkID            string     `json:"mark_id,omitempty"`
	ExpectedRevision  int64      `json:"expected_revision,omitempty"`
}

func (r MarkWrite) Validate() error {
	if r.SpaceID == "" || r.SessionID == "" || !validContextText(r.SessionID, 256) || r.ExpectedRevision < 0 {
		return ErrInvalid
	}
	switch r.Action {
	case "attach":
		if r.ContextID != "" && r.MarkID == "" && r.Evidence != nil && r.Evidence.EventID != "" && r.Evidence.Revision > 0 &&
			(r.Scope == "" || r.Scope == "point" || r.Scope == "conversation") {
			return nil
		}
	case "remove":
		if r.MarkID != "" && r.ExpectedRevision > 0 && r.ContextID == "" && r.Evidence == nil && r.Scope == "" && r.OwnConversationID == "" {
			return nil
		}
	}
	return ErrInvalid
}

// Exactly one selector is required. A mark ID requests its visible revision history.
type MarkLookup struct {
	SpaceID        string     `json:"space_id"`
	ConversationID string     `json:"conversation_id,omitempty"`
	Evidence       *SourceRef `json:"evidence,omitempty"`
	MarkID         string     `json:"mark_id,omitempty"`
}

type MarkPage struct {
	Status         string      `json:"status"`
	ConversationID string      `json:"conversation_id,omitempty"`
	Marks          []OwnerMark `json:"marks"`
}

func (r MarkLookup) Validate() error {
	if r.SpaceID == "" {
		return ErrInvalid
	}
	n := 0
	if r.ConversationID != "" {
		n++
	}
	if r.MarkID != "" {
		n++
	}
	if r.Evidence != nil {
		if r.Evidence.EventID == "" || r.Evidence.Revision <= 0 {
			return ErrInvalid
		}
		n++
	}
	if n != 1 {
		return ErrInvalid
	}
	return nil
}
