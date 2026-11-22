package model

var ErrConversationTagNeedsBinding = &taskRule{ErrConflict, "assigning a conversation tag requires a visible conversation-wide mark for the project"}

type ConversationTagWrite struct {
	SpaceID        string `json:"space_id"`
	ContextID      string `json:"context_id"`
	ConversationID string `json:"conversation_id"`
	TagID          string `json:"tag_id"`
	Action         string `json:"action"`
	SessionID      string `json:"session_id"`
}

func (r ConversationTagWrite) Validate() error {
	if r.SpaceID == "" || r.ContextID == "" || r.ConversationID == "" || r.TagID == "" ||
		r.SessionID == "" || !validContextText(r.SessionID, 256) {
		return ErrInvalid
	}
	if r.Action != "assign" && r.Action != "remove" {
		return ErrInvalid
	}
	return nil
}

type ConversationTagAssignment struct {
	ConversationID string  `json:"conversation_id"`
	Tag            TaskTag `json:"tag"`
	Assigned       bool    `json:"assigned"`
}

// TaggedConversationRequest selects a tag within one project. Results are
// ordered by stable conversation ID. Pass next_after to continue.
type TaggedConversationRequest struct {
	SpaceID   string `json:"space_id"`
	ContextID string `json:"context_id"`
	TagID     string `json:"tag_id,omitempty"`
	TagName   string `json:"tag_name,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	After     string `json:"after,omitempty"`
}

func (r TaggedConversationRequest) Validate() error {
	if r.SpaceID == "" || r.ContextID == "" || r.Limit < 0 || r.Limit > 100 || (r.TagID == "") == (r.TagName == "") {
		return ErrInvalid
	}
	if r.TagName != "" && (NormalizeContextName(r.TagName) == "" || !validContextText(r.TagName, 256)) {
		return ErrInvalid
	}
	return nil
}

type TaggedConversation struct {
	ConversationID string `json:"conversation_id"`
	Title          string `json:"title"`
	Provider       string `json:"provider"`
}

type TaggedConversationPage struct {
	Tag           TaskTag              `json:"tag"`
	Conversations []TaggedConversation `json:"conversations"`
	NextAfter     string               `json:"next_after,omitempty"`
}
