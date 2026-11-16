package model

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

const ProjectMapVersion = "owner-project-map/1"

type ProjectAlias struct {
	Origin    string `json:"origin"`
	CWDPrefix string `json:"cwd_prefix"`
}

type Project struct {
	ID        string         `json:"id"`
	Label     string         `json:"label"`
	Aliases   []ProjectAlias `json:"aliases,omitempty"`
	SourceIDs []string       `json:"source_ids,omitempty"`
}

type ProjectMap struct {
	Version  string    `json:"version"`
	Projects []Project `json:"projects"`
}

func ParseProjectMap(raw []byte) (ProjectMap, error) {
	var m ProjectMap
	if len(raw) > 1<<20 || !utf8.Valid(raw) {
		return m, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF || m.Version != ProjectMapVersion {
		return ProjectMap{}, ErrInvalid
	}
	return m, m.Validate()
}

func projectID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func (m ProjectMap) Validate() error {
	if m.Version != ProjectMapVersion && !(m.Version == "" && len(m.Projects) == 0) {
		return ErrInvalid
	}
	ids, sources, aliases := map[string]bool{}, map[string]bool{}, map[ProjectAlias]bool{}
	for _, p := range m.Projects {
		if !projectID(p.ID) || ids[p.ID] || strings.TrimSpace(p.Label) == "" || len(p.Label) > 4096 || !utf8.ValidString(p.Label) {
			return ErrInvalid
		}
		ids[p.ID] = true
		for _, id := range p.SourceIDs {
			if id == "" || len(id) > 256 || !utf8.ValidString(id) || sources[id] {
				return ErrInvalid
			}
			sources[id] = true
		}
		for _, a := range p.Aliases {
			if a.Origin == "" || len(a.Origin) > 256 || !utf8.ValidString(a.Origin) || !strings.HasPrefix(a.CWDPrefix, "/") || len(a.CWDPrefix) > 4096 || !utf8.ValidString(a.CWDPrefix) || strings.ContainsRune(a.CWDPrefix, 0) {
				return ErrInvalid
			}
			a.CWDPrefix = strings.TrimRight(a.CWDPrefix, "/")
			if aliases[a] {
				return ErrInvalid
			}
			aliases[a] = true
		}
	}
	return nil
}

// Resolve uses owner declarations only. Changed CWD is not an exact project scope.
func (m ProjectMap) Resolve(id, origin string, w *Workspace) (project, assignment string) {
	for _, p := range m.Projects {
		for _, source := range p.SourceIDs {
			if source == id {
				return p.ID, "override"
			}
		}
	}
	if w == nil || w.CWD == "" || w.CWDChanged {
		return "", "unassigned"
	}
	longest := -1
	for _, p := range m.Projects {
		for _, a := range p.Aliases {
			prefix := strings.TrimRight(a.CWDPrefix, "/")
			if a.Origin == origin && len(prefix) > longest && (w.CWD == prefix || strings.HasPrefix(w.CWD, prefix+"/")) {
				project, assignment, longest = p.ID, "alias", len(prefix)
			}
		}
	}
	if assignment == "" {
		assignment = "unassigned"
	}
	return
}
