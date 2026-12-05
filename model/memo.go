package model

import "time"

// DefaultPinBudget applies independently to the global memo and the project memo.
const DefaultPinBudget = 2000

type PinUsage struct {
	Scope      string `json:"scope"`
	Tokens     int    `json:"tokens"`
	Budget     int    `json:"budget"`
	OverBudget bool   `json:"over_budget"`
	Hint       string `json:"hint,omitempty"`
}

type MemoRequest struct {
	SpaceID     string `json:"space_id"`
	ContextName string `json:"context_name,omitempty"`
	ContextID   string `json:"context_id,omitempty"`
	// Pointers preserve omitted versus empty input and comparability for existing Go clients.
	Path         *[]string   `json:"path,omitempty"`
	View         string      `json:"view,omitempty"`
	Cursor       string      `json:"cursor,omitempty"`
	KnownOutline *[]MemoHead `json:"known_outline,omitempty"`
	Budget       int         `json:"budget,omitempty"` // zero selects DefaultPinBudget
}

type MemoResult struct {
	Global            MemoSection  `json:"global,omitzero"`
	Context           *MemoSection `json:"context,omitempty"`
	AncestorOutline   *MemoOutline `json:"ancestor_outline,omitempty"`
	OutlineHeads      []MemoHead   `json:"outline_heads,omitzero"`
	SurfaceContextIDs []string     `json:"surface_context_ids,omitempty"`
}

type MemoSection struct {
	ContextID string      `json:"context_id,omitempty"`
	Name      string      `json:"name,omitempty"`
	Entries   []MemoEntry `json:"entries"`
	Tokens    int         `json:"tokens"`
	Budget    int         `json:"budget"`
}

type MemoEntry struct {
	Ref       MemoryRef `json:"ref"`
	Kind      string    `json:"kind"`
	Statement string    `json:"statement"`
	Source    SpanRef   `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
	Tokens    int       `json:"tokens"`
}

// MemoHead identifies the visible revision. Receiving a head does not imply the window saw its text.
type MemoHead struct {
	ContextID string `json:"context_id"`
	NoteID    string `json:"note_id"`
	Revision  int64  `json:"revision"`
}

type MemoHeading struct {
	MemoHead
	Name  string   `json:"name"`
	Path  []string `json:"path,omitempty"`
	Title string   `json:"title"`
}

type MemoOutline struct {
	Block      string        `json:"block"`
	Entries    []MemoHeading `json:"entries"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

func (r MemoRequest) Validate() error {
	lookup := ContextLookup{SpaceID: r.SpaceID, ID: r.ContextID, Name: r.ContextName}
	if r.Path != nil {
		lookup.Path = *r.Path
		if len(lookup.Path) == 0 {
			return InvalidField("path must contain at least one area name")
		}
	}
	if err := lookup.Validate(); err != nil {
		return err
	}
	switch {
	case r.Budget < 0:
		return InvalidField("the configured memo token budget must be nonnegative")
	case r.View != "" && r.View != "window" && r.View != "outline":
		return InvalidField("view must be window, outline, or omitted for full memos")
	case r.View != "" && lookup.ID == "" && lookup.Name == "" && len(lookup.Path) == 0:
		return InvalidField("window and outline require context_id, context_name or path")
	case r.Cursor != "" && r.View != "outline":
		return InvalidField("continue a memo cursor with view=outline")
	case r.KnownOutline != nil && r.View == "":
		return InvalidField("known_outline requires window or outline")
	}
	return nil
}
