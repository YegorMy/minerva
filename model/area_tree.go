package model

// AreaTreeRequest reads direct neighbors or current items in one canonical home.
type AreaTreeRequest struct {
	SpaceID string `json:"space_id"`
	AreaID  string `json:"area_id"`
	View    string `json:"view,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
}

func (r AreaTreeRequest) Validate() error {
	switch {
	case r.SpaceID == "" || r.AreaID == "":
		return InvalidField("space_id and area_id from context_find are required")
	case r.View != "" && r.View != "neighbors" && r.View != "items":
		return InvalidField("view must be neighbors or items")
	case r.Limit < 0 || r.Limit > 50:
		return InvalidField("limit must be 1 to 50, or omitted for 12")
	}
	return nil
}

type AreaNeighbor struct {
	ID                    string   `json:"id"`
	Name                  string   `json:"name"`
	Description           string   `json:"description"`
	OpenTasks             int      `json:"open_tasks"`
	Notes                 int      `json:"notes"`
	PublishedProjectNotes int      `json:"published_project_notes"`
	HasMemo               bool     `json:"has_memo"`
	Tags                  []string `json:"tags"`
}

type AreaPlacement struct {
	AreaID string `json:"area_id"`
	// Nil means the historical placement has no recorded actor or basis.
	Actor *string           `json:"actor"`
	Basis *TaskSourceChoice `json:"basis"`
}

type AreaItem struct {
	Kind      string        `json:"kind"`
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Placement AreaPlacement `json:"placement"`
	Tags      []string      `json:"tags"`
}

type AreaTreeResult struct {
	AreaID     string         `json:"area_id"`
	View       string         `json:"view"`
	Parents    []AreaNeighbor `json:"parents"`
	Children   []AreaNeighbor `json:"children"`
	Items      []AreaItem     `json:"items"`
	Block      string         `json:"block,omitempty"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

var ErrAreaCursor = &taskRule{ErrInvalid, "Открой первую страницу заново и используй её курсор с тем же запросом."}
