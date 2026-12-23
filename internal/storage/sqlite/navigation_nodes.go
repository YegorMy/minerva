package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type nodeSource struct {
	id, title, provider, origin, project, assignment string
	workspace                                        *model.Workspace
}

// Conversation/workspace metadata only: no event body, vector, or model read.
func (s *Store) nodeSources(ctx context.Context, c querier, auth model.Auth, r model.NodeListRequest, projects model.ProjectMap) ([]nodeSource, error) {
	if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceSearch, ""); err != nil {
		return nil, err
	}
	query := `SELECT c.id,c.title,c.provider,c.origin,cw.workspace FROM conversations c
 LEFT JOIN conversation_workspace cw ON cw.conversation_id=c.id
 WHERE c.space_id=? AND c.deleted=0 AND (?='' OR c.provider=?)
 AND EXISTS(SELECT 1 FROM events e WHERE e.conversation_id=c.id AND e.deleted=0)`
	args := []any{r.SpaceID, r.Provider, r.Provider}
	if r.Parent.SourceID != "" {
		query += " AND c.id=?"
		args = append(args, r.Parent.SourceID)
	}
	rows, err := c.QueryContext(ctx, query+" ORDER BY c.id", args...)
	if err != nil {
		return nil, err
	}
	var all []nodeSource
	for rows.Next() {
		var x nodeSource
		var workspace sql.NullString
		if err = rows.Scan(&x.id, &x.title, &x.provider, &x.origin, &workspace); err != nil {
			break
		}
		if workspace.Valid && json.Unmarshal([]byte(workspace.String), &x.workspace) != nil {
			err = model.ErrInvalid
			break
		}
		x.project, x.assignment = projects.Resolve(x.id, x.origin, x.workspace)
		if x.title == "" {
			x.title = x.id
		}
		all = append(all, x)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, x := range all {
		if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, x.id); err != nil {
			if errors.Is(err, model.ErrDenied) && ctx.Err() == nil {
				continue
			}
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

func nodeSummary(ref model.NodeRef, label string, sources []nodeSource) model.Node {
	n := model.Node{Ref: ref, Label: label, SourceCount: len(sources), Providers: map[string]int{}}
	for _, x := range sources {
		n.Providers[x.provider]++
		if x.workspace == nil || x.workspace.CWD == "" {
			n.UnknownWorkspaceSources++
		}
		if x.workspace != nil && x.workspace.CWDChanged {
			n.MixedSources++
		}
	}
	if ref.Kind == "source" || ref.Kind == "day" {
		x := sources[0]
		n.Provider, n.Origin, n.Workspace, n.Assignment = x.provider, x.origin, x.workspace, x.assignment
		n.SourceKind = "conversation"
		switch x.provider {
		case "aluna", "claude", "codex", "opencode":
			n.SourceKind = "session"
		case "hivedocs":
			n.SourceKind = "document"
		}
	}
	return n
}

func workspaceRef(x nodeSource) model.NodeRef {
	r := model.NodeRef{Kind: "workspace", ProjectID: x.project, Origin: x.origin}
	if x.workspace != nil {
		r.CWD = x.workspace.CWD
	}
	return r
}

func nodePage(nodes []model.Node, offset, limit int) model.NodeListResult {
	if limit == 0 {
		limit = 50
	}
	keys := map[model.NodeRef]string{}
	for _, n := range nodes {
		b, _ := json.Marshal(n.Ref)
		keys[n.Ref] = string(b)
	}
	sort.Slice(nodes, func(i, j int) bool { return keys[nodes[i].Ref] < keys[nodes[j].Ref] })
	p := model.NodeListResult{Items: []model.Node{}, Total: len(nodes), Offset: offset, Limit: limit}
	if offset < len(nodes) {
		end := offset + min(limit, len(nodes)-offset)
		p.Items = nodes[offset:end]
		p.Truncated = end < len(nodes)
	}
	return p
}

func (s *Store) ListNodes(ctx context.Context, auth model.Auth, r model.NodeListRequest, projects model.ProjectMap) (model.NodeListResult, error) {
	if err := r.Validate(); err != nil {
		return model.NodeListResult{}, err
	}
	ref := r.Parent
	if ref == (model.NodeRef{}) {
		ref.Kind = "root"
	}
	opened, err := s.OpenNode(ctx, auth, model.NodeOpenRequest{SpaceID: r.SpaceID, Node: ref, Provider: r.Provider, Offset: r.Offset, Limit: r.Limit, Zone: r.Zone}, projects)
	return opened.Children, err
}

func (s *Store) OpenNode(ctx context.Context, auth model.Auth, r model.NodeOpenRequest, projects model.ProjectMap) (model.NodeOpenResult, error) {
	var out model.NodeOpenResult
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := projects.Validate(); err != nil {
		return out, err
	}
	err := s.snapshot(ctx, func(c querier) error {
		all, err := s.nodeSources(ctx, c, auth, model.NodeListRequest{SpaceID: r.SpaceID, Provider: r.Provider, Parent: r.Node}, projects)
		if err != nil {
			return err
		}
		ref, label := r.Node, "Memory"
		projectLabels := map[string]string{}
		for _, p := range projects.Projects {
			projectLabels[p.ID] = p.Label
		}
		var selected []nodeSource
		switch ref.Kind {
		case "root":
			selected = all
		case "project":
			var ok bool
			if label, ok = projectLabels[ref.ProjectID]; !ok {
				return model.ErrNotFound
			}
			for _, x := range all {
				if x.project == ref.ProjectID {
					selected = append(selected, x)
				}
			}
		case "unassigned":
			label = "Unassigned"
			for _, x := range all {
				if x.project == "" {
					selected = append(selected, x)
				}
			}
		case "workspace":
			label = ref.CWD
			if label == "" {
				label = "Unknown workspace"
			}
			for _, x := range all {
				if workspaceRef(x) == ref {
					selected = append(selected, x)
				}
			}
			if len(selected) == 0 {
				return missingFor(auth)
			}
		case "source", "day":
			for _, x := range all {
				if x.id == ref.SourceID {
					selected = append(selected, x)
					label = x.title
				}
			}
			if len(selected) == 0 {
				return missingFor(auth)
			}
		}
		out.Node = nodeSummary(ref, label, selected)
		var children []model.Node
		switch ref.Kind {
		case "root":
			groups := map[string][]nodeSource{"": nil}
			for id := range projectLabels {
				groups[id] = nil
			}
			for _, x := range selected {
				groups[x.project] = append(groups[x.project], x)
			}
			for id, sources := range groups {
				r := model.NodeRef{Kind: "project", ProjectID: id}
				label := projectLabels[id]
				if id == "" {
					r.Kind, label = "unassigned", "Unassigned"
				}
				children = append(children, nodeSummary(r, label, sources))
			}
		case "project", "unassigned":
			groups := map[model.NodeRef][]nodeSource{}
			for _, x := range selected {
				key := workspaceRef(x)
				groups[key] = append(groups[key], x)
			}
			for key, sources := range groups {
				label := key.CWD
				if label == "" {
					label = "Unknown workspace"
				}
				children = append(children, nodeSummary(key, label, sources))
			}
		case "workspace":
			for _, x := range selected {
				children = append(children, nodeSummary(model.NodeRef{Kind: "source", SourceID: x.id}, x.title, []nodeSource{x}))
			}
		case "source", "day":
			zone := r.Zone
			if zone == "" {
				zone = "UTC"
			}
			if ref.Kind == "day" {
				zone = ref.Zone
			}
			days, count, anchors, err := s.nodeDays(ctx, c, auth, r.SpaceID, selected[0], zone)
			if err != nil {
				return err
			}
			out.Node.RecordCount, out.Node.Anchors = &count, anchors
			if ref.Kind == "source" {
				children = days
			} else {
				found := false
				for _, d := range days {
					if d.Ref == ref {
						out.Node, found = d, true
						break
					}
				}
				if !found {
					return model.ErrNotFound
				}
			}
		}
		out.Children = nodePage(children, r.Offset, r.Limit)
		return nil
	})
	if err != nil {
		return model.NodeOpenResult{}, err
	}
	return out, nil
}
