package model

import "fmt"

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
	switch {
	case r.SpaceID == "":
		return fmt.Errorf("%w: space_id is required", ErrInvalid)
	case r.SessionID == "" || !validContextText(r.SessionID, 256):
		return fmt.Errorf("%w: session_id must be 1 to 256 UTF-8 bytes without control characters", ErrInvalid)
	case r.ExpectedRevision < 0:
		return fmt.Errorf("%w: expected_revision must be nonnegative", ErrInvalid)
	}
	switch r.Action {
	case "attach":
		switch {
		case r.Evidence == nil || r.Evidence.EventID == "" || r.Evidence.Revision <= 0:
			return fmt.Errorf("%w: attach requires evidence.event_id and a positive evidence.revision", ErrInvalid)
		case r.ContextID == "" || r.MarkID != "":
			return fmt.Errorf("%w: attach requires context_id and an empty mark_id", ErrInvalid)
		case r.Scope != "" && r.Scope != "point" && r.Scope != "conversation":
			return fmt.Errorf("%w: scope must be point, conversation or omitted", ErrInvalid)
		}
	case "remove":
		if r.MarkID == "" || r.ExpectedRevision <= 0 {
			return fmt.Errorf("%w: remove requires mark_id and a positive expected_revision", ErrInvalid)
		}
		if r.ContextID != "" || r.Evidence != nil || r.Scope != "" || r.OwnConversationID != "" {
			return fmt.Errorf("%w: omit context_id, evidence, scope and own_conversation_id on remove", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: action must be attach or remove", ErrInvalid)
	}
	return nil
}

// Exactly one selector is required. A mark ID requests its visible revision history.
type MarkLookup struct {
	SpaceID        string     `json:"space_id"`
	ConversationID string     `json:"conversation_id,omitempty"`
	Evidence       *SourceRef `json:"evidence,omitempty"`
	MarkID         string     `json:"mark_id,omitempty"`
}

type MarkPage struct {
	Status               string      `json:"status"`
	ConversationID       string      `json:"conversation_id,omitempty"`
	Marks                []OwnerMark `json:"marks"`
	ConversationContexts []OwnerMark `json:"conversation_contexts,omitempty"`
	MessageMarks         []OwnerMark `json:"message_marks,omitempty"`
}

func (r MarkLookup) Validate() error {
	if r.SpaceID == "" {
		return ErrReadSpace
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
			return &taskRule{ErrInvalid, "provide evidence.event_id and a positive evidence.revision from a source result"}
		}
		n++
	}
	if n != 1 {
		return &taskRule{ErrInvalid, "provide one lookup selector, for example conversation_id or evidence"}
	}
	return nil
}
