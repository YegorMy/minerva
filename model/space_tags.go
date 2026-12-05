package model

// TagEdit applies one dictionary word to one visible object. A conversation can
// have a separate assignment for each marked area.
type TagEdit struct {
	SpaceID   string            `json:"space_id"`
	Kind      string            `json:"kind"`
	ID        string            `json:"id"`
	Tag       string            `json:"tag"`
	Op        string            `json:"op"`
	ContextID string            `json:"context_id,omitempty"`
	Source    *TaskSourceChoice `json:"source"`
	RequestID string            `json:"request_id"`
	SessionID string            `json:"session_id,omitempty"`
}

func (r TagEdit) Validate() error {
	switch {
	case r.SpaceID == "" || r.ID == "":
		return InvalidField("space_id and id are required")
	case r.Kind != "area" && r.Kind != "note" && r.Kind != "task" && r.Kind != "project_note" && r.Kind != "conversation":
		return InvalidField("kind must be area, note, task, project_note or conversation")
	case r.Op != "tag" && r.Op != "untag":
		return InvalidField("op must be tag or untag")
	case !requiredNoteField(r.Tag, 256):
		return InvalidField("tag must have a name within 256 UTF-8 bytes")
	case r.ContextID != "" && r.Kind != "conversation":
		return InvalidField("context_id selects the binding area of a conversation")
	case !requiredNoteField(r.RequestID, MaxRequestIDBytes) || r.Source == nil:
		return InvalidField("provide request_id and source with kind self or ref")
	case !validContextText(r.SessionID, 256):
		return InvalidField("session_id allows up to 256 UTF-8 bytes without control characters")
	}
	return ValidatePlacementSource(r.Source)
}

type TagReceipt struct {
	Kind      string           `json:"kind"`
	ID        string           `json:"id"`
	TagID     string           `json:"tag_id,omitempty"`
	Tag       string           `json:"tag"`
	ContextID string           `json:"context_id,omitempty"`
	Op        string           `json:"op"`
	RequestID string           `json:"request_id"`
	Changed   bool             `json:"changed"`
	Actor     string           `json:"actor"`
	Basis     TaskSourceChoice `json:"basis"`
}
type TagFind struct {
	SpaceID string `json:"space_id"`
	Tag     string `json:"tag,omitempty"`
	TagID   string `json:"tag_id,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

func (r TagFind) Validate() error {
	if r.SpaceID == "" || (r.Tag == "") == (r.TagID == "") || (r.Tag != "" && !requiredNoteField(r.Tag, 256)) {
		return InvalidField("supply space_id and exactly one of tag (name) or tag_id")
	}
	if r.Limit < 0 || r.Limit > 50 {
		return InvalidField("limit must be 1 to 50, or omitted for 12")
	}
	return nil
}

type TaggedObject struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Title string `json:"title"`
}
type TagPage struct {
	TagID      string         `json:"tag_id,omitempty"`
	Items      []TaggedObject `json:"items"`
	Total      int            `json:"total"`
	NextCursor string         `json:"next_cursor,omitempty"`
}
