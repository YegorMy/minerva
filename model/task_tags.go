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
	if r.SpaceID == "" || r.ContextID == "" || r.SessionID == "" || !validContextText(r.SessionID, 256) || NormalizeContextName(r.Name) == "" || !validContextText(r.Name, 256) {
		return ErrInvalid
	}
	if r.Description != nil && !validContextText(*r.Description, 2048) {
		return ErrInvalid
	}
	if (r.Action == "create" && r.ID == "") || (r.Action == "rename" && r.ID != "") {
		return nil
	}
	return ErrInvalid
}
