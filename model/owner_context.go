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
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
}

type ContextLookup struct {
	SpaceID string `json:"space_id"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type ContextMatches struct {
	Exact      *OwnerContext  `json:"exact,omitempty"`
	Candidates []OwnerContext `json:"candidates"`
}

type ContextWrite struct {
	SessionID   string `json:"session_id,omitempty"`
	SpaceID     string `json:"space_id"`
	Action      string `json:"action"`
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	TargetID    string `json:"target_id,omitempty"`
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
	case r.ID != "" && r.Name != "":
		return &taskRule{ErrInvalid, "omit name when selecting a context by ID"}
	case r.Limit < 0 || r.Limit > 50:
		return &taskRule{ErrInvalid, "limit must be 0 to 50"}
	case !validContextText(r.Name, 256) || (r.Name != "" && NormalizeContextName(r.Name) == ""):
		return &taskRule{ErrInvalid, "name must have visible text within 256 UTF-8 bytes and contain no control characters"}
	}
	return nil
}

func (r ContextWrite) Validate() error {
	if r.SpaceID == "" || !validContextText(r.SessionID, 256) || !validContextText(r.Name, 256) || !validContextText(r.Description, 2048) {
		return &taskRule{ErrInvalid, "space_id is required; session_id and name allow up to 256 UTF-8 bytes and description up to 2048, without control characters"}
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
	case "merge":
		if r.ID != "" && r.TargetID != "" && r.Name == "" && r.Description == "" {
			return nil
		}
	}
	return &taskRule{ErrInvalid, "create takes name; rename or alias takes id and name; merge takes id and target_id. Only create accepts description"}
}
