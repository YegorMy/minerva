package model

type TaskTag struct {
	ID          string `json:"id"`
	ContextID   string `json:"context_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type TaskTagLookup struct {
	SpaceID   string `json:"space_id"`
	ContextID string `json:"context_id"`
}

type TaskTagPage struct {
	Tags []TaskTag `json:"tags"`
}

type TaskTagWrite struct {
	SpaceID     string  `json:"space_id"`
	ContextID   string  `json:"context_id"`
	SessionID   string  `json:"session_id"`
	Action      string  `json:"action"`
	ID          string  `json:"id,omitempty"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

func (r TaskTagWrite) Validate() error {
	switch {
	case r.SpaceID == "" || r.ContextID == "":
		return &taskRule{ErrInvalid, "space_id and context_id are required"}
	case r.SessionID == "" || !validContextText(r.SessionID, 256):
		return &taskRule{ErrInvalid, "session_id must be 1 to 256 UTF-8 bytes without control characters"}
	case NormalizeContextName(r.Name) == "" || !validContextText(r.Name, 256):
		return &taskRule{ErrInvalid, "name is required and must be at most 256 UTF-8 bytes without control characters"}
	case r.Description != nil && !validContextText(*r.Description, 2048):
		return &taskRule{ErrInvalid, "description must be at most 2048 UTF-8 bytes without control characters"}
	case r.Action != "create" && r.Action != "rename":
		return &taskRule{ErrInvalid, "action must be create or rename"}
	case r.Action == "create" && r.ID != "":
		return &taskRule{ErrInvalid, "omit id when creating a tag"}
	case r.Action == "rename" && r.ID == "":
		return &taskRule{ErrInvalid, "rename requires id"}
	}
	return nil
}
