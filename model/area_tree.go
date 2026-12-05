package model

import "fmt"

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
	Action     string `json:"action,omitempty"`
	FromAreaID string `json:"from_area_id,omitempty"`
	Version    int64  `json:"placement_version"`
	AreaID     string `json:"area_id"`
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

// An omitted basis on first placement records the writer's own decision.
func ValidatePlacementSource(source *TaskSourceChoice) error {
	if source != nil {
		switch source.Kind {
		case "self":
			if source.Ref != nil || source.Span != nil || source.Quote != "" {
				return InvalidField("self takes no source coordinates or quotation")
			}
		case TaskSourceRef:
			if err := source.Validate(); err != nil {
				return err
			}
		default:
			return InvalidField("source.kind must be self or ref to an owner message")
		}
	}
	return nil
}

type AreaMove struct {
	SpaceID                  string            `json:"space_id"`
	Kind                     string            `json:"kind"`
	ID                       string            `json:"id"`
	ToAreaID                 string            `json:"to_area_id"`
	ExpectedPlacementVersion *int64            `json:"expected_placement_version"`
	RequestID                string            `json:"request_id"`
	SessionID                string            `json:"session_id,omitempty"`
	Source                   *TaskSourceChoice `json:"source"`
}

func (r AreaMove) Validate() error {
	switch {
	case r.SpaceID == "" || r.ID == "" || r.ToAreaID == "":
		return InvalidField("space_id, id and to_area_id are required")
	case r.Kind != "task" && r.Kind != "note" && r.Kind != "project_note":
		return InvalidField("kind must be task, note or project_note")
	case r.ExpectedPlacementVersion == nil || *r.ExpectedPlacementVersion < 0:
		return InvalidField("pass expected_placement_version from area_tree items or a conflict; older items start at 0")
	case !requiredNoteField(r.RequestID, MaxRequestIDBytes) || r.Source == nil:
		return InvalidField("provide a request_id and source with kind self or ref")
	case !validContextText(r.SessionID, 256):
		return InvalidField("session_id allows up to 256 UTF-8 bytes without control characters")
	}
	return ValidatePlacementSource(r.Source)
}

type AreaMoveReceipt struct {
	RequestID  string           `json:"request_id"`
	Kind       string           `json:"kind"`
	ID         string           `json:"id"`
	FromAreaID string           `json:"from_area_id"`
	ToAreaID   string           `json:"to_area_id"`
	Version    int64            `json:"placement_version"`
	Actor      string           `json:"actor"`
	Basis      TaskSourceChoice `json:"basis"`
}

type PlacementConflict struct {
	AreaID  string `json:"current_area_id"`
	Version int64  `json:"placement_version"`
}

func (e *PlacementConflict) Error() string {
	return fmt.Sprintf("placement conflict: current_area_id=%s placement_version=%d", e.AreaID, e.Version)
}
func (e *PlacementConflict) Unwrap() error { return ErrConflict }
