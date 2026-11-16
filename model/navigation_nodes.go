package model

import (
	"time"
	"unicode/utf8"
)

// NodeRef is a metadata view, not a new canonical source or an authorization grant.
type NodeRef struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"project_id,omitempty"`
	Origin    string `json:"origin,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	SourceID  string `json:"source_id,omitempty"`
	Day       string `json:"day,omitempty"`
	Zone      string `json:"zone,omitempty"`
}

func (r NodeRef) Validate() error {
	if r.ProjectID != "" && !projectID(r.ProjectID) || len(r.Origin) > 256 || len(r.CWD) > 4096 || len(r.SourceID) > 256 || !utf8.ValidString(r.Origin+r.CWD+r.SourceID) {
		return ErrInvalid
	}
	remaining := r
	remaining.Kind = ""
	switch r.Kind {
	case "root", "unassigned":
	case "project":
		if r.ProjectID == "" {
			return ErrInvalid
		}
		remaining.ProjectID = ""
	case "workspace":
		remaining.ProjectID, remaining.Origin, remaining.CWD = "", "", ""
	case "source":
		if r.SourceID == "" {
			return ErrInvalid
		}
		remaining.SourceID = ""
	case "day":
		if r.SourceID == "" || r.Zone == "" || r.Zone == "Local" {
			return ErrInvalid
		}
		if _, err := time.LoadLocation(r.Zone); err != nil {
			return ErrInvalid
		}
		if r.Day != "unknown" {
			if _, err := time.Parse("2006-01-02", r.Day); err != nil {
				return ErrInvalid
			}
		}
		remaining.SourceID, remaining.Day, remaining.Zone = "", "", ""
	default:
		return ErrInvalid
	}
	if remaining != (NodeRef{}) {
		return ErrInvalid
	}
	return nil
}

type NodeListRequest struct {
	SpaceID  string  `json:"space_id"`
	Parent   NodeRef `json:"parent,omitempty"`
	Provider string  `json:"provider,omitempty"`
	Offset   int     `json:"offset,omitempty"`
	Limit    int     `json:"limit,omitempty"`
	Zone     string  `json:"zone,omitempty"`
}

func (r NodeListRequest) Validate() error {
	if r.SpaceID == "" || len(r.Provider) > 256 || !utf8.ValidString(r.Provider) || r.Offset < 0 || r.Limit < 0 || r.Limit > 200 || r.Zone == "Local" {
		return ErrInvalid
	}
	if r.Zone != "" {
		if _, err := time.LoadLocation(r.Zone); err != nil {
			return ErrInvalid
		}
	}
	if r.Parent == (NodeRef{}) {
		return nil // root is the explicitly documented list default
	}
	return r.Parent.Validate()
}

type NodeOpenRequest struct {
	SpaceID  string  `json:"space_id"`
	Node     NodeRef `json:"node"`
	Provider string  `json:"provider,omitempty"`
	Offset   int     `json:"offset,omitempty"`
	Limit    int     `json:"limit,omitempty"`
	Zone     string  `json:"zone,omitempty"`
}

func (r NodeOpenRequest) Validate() error {
	if err := r.Node.Validate(); err != nil {
		return err
	}
	return (NodeListRequest{SpaceID: r.SpaceID, Parent: r.Node, Provider: r.Provider, Offset: r.Offset, Limit: r.Limit, Zone: r.Zone}).Validate()
}

type Node struct {
	Ref                     NodeRef        `json:"ref"`
	Label                   string         `json:"label"`
	SourceCount             int            `json:"source_count"`
	MixedSources            int            `json:"mixed_sources"`
	UnknownWorkspaceSources int            `json:"unknown_workspace_sources"`
	Providers               map[string]int `json:"providers"`
	Provider                string         `json:"provider,omitempty"`
	Origin                  string         `json:"origin,omitempty"`
	SourceKind              string         `json:"source_kind,omitempty"`
	Workspace               *Workspace     `json:"workspace,omitempty"`
	Assignment              string         `json:"assignment,omitempty"`
	RecordCount             *int           `json:"record_count,omitempty"`
	Anchors                 []SourceRef    `json:"anchors,omitempty"`
}

type NodeListResult struct {
	Items     []Node `json:"items"`
	Total     int    `json:"total"`
	Offset    int    `json:"offset"`
	Limit     int    `json:"limit"`
	Truncated bool   `json:"truncated"`
}

type NodeOpenResult struct {
	Node     Node           `json:"node"`
	Children NodeListResult `json:"children"`
}
