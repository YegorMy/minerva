package model

type TaskListRequest struct {
	ContextID    string `json:"context_id,omitempty"`
	SelfAssigned bool   `json:"self_assigned,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	SpaceID      string `json:"space_id"`
	Urgent       *bool  `json:"urgent,omitempty"`
	Assignee     string `json:"assignee,omitempty"`
	TagName      string `json:"tag_name,omitempty"`
}

func (r TaskListRequest) Validate() error {
	if r.SpaceID == "" {
		return &taskRule{ErrInvalid, "space_id is required"}
	}
	if r.Limit < 0 || r.Limit > 200 {
		return &taskRule{ErrInvalid, "limit must be between 1 and 200, or omitted for 50"}
	}
	if r.Assignee != "" && !validTaskAssignee(r.Assignee) {
		return &taskRule{ErrInvalid, "assignee must be owner, agent, agent:NAME, or other:NAME"}
	}
	if r.TagName != "" && (NormalizeContextName(r.TagName) == "" || !validContextText(r.TagName, 256)) {
		return &taskRule{ErrInvalid, "tag_name must have a nonempty name within 256 UTF-8 bytes, without control characters"}
	}
	return nil
}

type ListedTask struct {
	ContextNotePointer
	ContextID   string `json:"context_id"`
	ContextName string `json:"context_name"`
}

type TaskList struct {
	Total     int          `json:"total"`
	Truncated bool         `json:"truncated"`
	Tasks     []ListedTask `json:"tasks"`
}
