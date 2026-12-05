package model

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// OwnerContext is a named part of the owner's life or work. Its ID survives renames.
type OwnerContext struct {
	ID              string       `json:"id"`
	Kind            string       `json:"kind"`
	Name            string       `json:"name"`
	Description     string       `json:"description,omitempty"`
	Aliases         []string     `json:"aliases,omitempty"`
	PrimaryParentID string       `json:"primary_parent_id,omitempty"`
	ParentIDs       []string     `json:"parent_ids,omitempty"`
	Path            []string     `json:"path,omitempty"`
	Receipt         *AreaReceipt `json:"receipt,omitempty"`
}

type AreaReceipt struct {
	RequestID string `json:"request_id"`
	Action    string `json:"action"`
	AreaID    string `json:"area_id"`
	ChangeID  int64  `json:"change_id"`
}

// AreaNameConflict contains only an incumbent visible to the writer.
type AreaNameConflict struct{ Candidate *OwnerContext }

func (e *AreaNameConflict) Error() string { return "name or alias already belongs to a sibling area" }
func (e *AreaNameConflict) Unwrap() error { return ErrConflict }

var ErrAreaCycle = &taskRule{ErrConflict, "the resulting graph would contain a cycle"}
var ErrAmbiguousArea = &taskRule{ErrConflict, "ambiguous area name; use context_find to choose a path or ID"}

type ContextLookup struct {
	SpaceID string   `json:"space_id"`
	ID      string   `json:"id,omitempty"`
	Name    string   `json:"name,omitempty"`
	Limit   int      `json:"limit,omitempty"`
	Path    []string `json:"path,omitempty"`
	Cursor  string   `json:"cursor,omitempty"`
	AfterID string   `json:"after_id,omitempty"`
}

type ContextMatches struct {
	Exact      *OwnerContext  `json:"exact,omitempty"`
	Candidates []OwnerContext `json:"candidates"`
	NextCursor string         `json:"next_cursor,omitempty"`
	NextAfter  string         `json:"next_after,omitempty"`
}

type ContextWrite struct {
	SessionID   string            `json:"session_id,omitempty"`
	SpaceID     string            `json:"space_id"`
	Action      string            `json:"action"`
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	TargetID    string            `json:"target_id,omitempty"`
	ParentIDs   []string          `json:"parent_ids,omitempty"`
	ParentID    string            `json:"parent_id,omitempty"`
	RequestID   string            `json:"request_id,omitempty"`
	Source      *TaskSourceChoice `json:"source,omitempty"`
}

func NormalizeContextName(name string) string {
	s := strings.Join(strings.Fields(norm.NFKC.String(name)), " ")
	return norm.NFKC.String(cases.Fold().String(s))
}

func validContextText(s string, max int) bool {
	return utf8.ValidString(s) && len(s) <= max && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (r ContextLookup) Validate() error {
	switch {
	case r.SpaceID == "":
		return ErrReadSpace
	case r.Cursor != "" && (r.AfterID != "" || r.ID != "" || r.Name != "" || len(r.Path) != 0):
		return InvalidField("use cursor only for the area catalog, without selectors or after_id")
	case len(r.Path) > 0 && (r.Name != "" || r.ID != ""):
		return InvalidField("select exactly one of id, name or path segments")
	case r.ID != "" && r.Name != "":
		return &taskRule{ErrInvalid, "omit name when selecting a context by ID"}
	case r.Limit < 0 || r.Limit > 50:
		return &taskRule{ErrInvalid, "limit must be 0 to 50"}
	case !validContextText(r.Name, 256) || (r.Name != "" && NormalizeContextName(r.Name) == ""):
		return &taskRule{ErrInvalid, "name must have visible text within 256 UTF-8 bytes and contain no control characters"}
	}
	for _, segment := range r.Path {
		if !validContextText(segment, 256) || NormalizeContextName(segment) == "" {
			return InvalidField("each path segment must contain a name of at most 256 bytes")
		}
	}
	return nil
}

func (r ContextWrite) Validate() error {
	if r.SpaceID == "" || !validContextText(r.SessionID, 256) || !validContextText(r.Name, 256) || !validContextText(r.Description, 2048) {
		return &taskRule{ErrInvalid, "space_id is required; session_id and name allow up to 256 UTF-8 bytes and description up to 2048, without control characters"}
	}
	if r.RequestID != "" && (!requiredNoteField(r.RequestID, MaxRequestIDBytes) || r.Source == nil) {
		return InvalidField("provide a valid request_id and source.kind self or ref")
	}
	if r.RequestID == "" && (r.Source != nil || r.ParentIDs != nil || r.ParentID != "" || r.Action == "link" || r.Action == "unlink") {
		return InvalidField("graph edits require request_id and source")
	}
	if r.Source != nil {
		switch r.Source.Kind {
		case "self":
			if r.Source.Ref != nil || r.Source.Span != nil || r.Source.Quote != "" {
				return InvalidField("self takes no source coordinates or quotation")
			}
		case TaskSourceRef:
			if err := r.Source.Validate(); err != nil {
				return err
			}
		default:
			return InvalidField("source.kind must be self or ref to an owner message")
		}
	}
	if r.ParentIDs != nil && r.Action != "create" || r.ParentID != "" && r.Action != "link" && r.Action != "unlink" {
		return InvalidField("use parent_ids on create and parent_id on link or unlink")
	}
	for _, parent := range r.ParentIDs {
		if parent == "" {
			return InvalidField("parent_ids must contain area IDs")
		}
	}
	name := NormalizeContextName(r.Name)
	switch r.Action {
	case "create":
		if name != "" && r.ID == "" && r.TargetID == "" {
			return nil
		}
	case "rename", "alias":
		if r.ID != "" && name != "" && r.TargetID == "" && r.Description == "" {
			return nil
		}
	case "link", "unlink":
		if r.ID != "" && r.ParentID != "" && r.TargetID == "" && r.Name == "" && r.Description == "" {
			return nil
		}
	case "merge":
		if r.ID != "" && r.TargetID != "" && r.Name == "" && r.Description == "" {
			return nil
		}
	}
	return &taskRule{ErrInvalid, "create takes name and optional parent_ids; link or unlink takes id and parent_id; rename or alias takes id and name; merge takes id and target_id. Only create accepts description"}
}
