package model

type TaskListRequest struct {
	SpaceID  string `json:"space_id"`
	Urgent   *bool  `json:"urgent,omitempty"`
	Assignee string `json:"assignee,omitempty"`
	TagName  string `json:"tag_name,omitempty"`
}

func (r TaskListRequest) Validate() error {
	if r.SpaceID == "" || (r.Assignee != "" && !validTaskAssignee(r.Assignee)) {
		return ErrInvalid
	}
	if r.TagName != "" && (NormalizeContextName(r.TagName) == "" || !validContextText(r.TagName, 256)) {
		return ErrInvalid
	}
	return nil
}

type ListedTask struct {
	ContextNotePointer
	ContextID   string `json:"context_id"`
	ContextName string `json:"context_name"`
}

type TaskList struct {
	Tasks []ListedTask `json:"tasks"`
}
