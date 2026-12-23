package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type areaNode struct {
	model.OwnerContext
	key      string
	names    map[string]bool // primary and aliases, already normalized on write
	children []string
}

type areaGraph struct {
	nodes   map[string]*areaNode
	ordered []*areaNode
}

func readAreaGraph(ctx context.Context, q querier, space string) (*areaGraph, error) {
	g := &areaGraph{nodes: map[string]*areaNode{}}
	args := []any{space}
	err := graphRows(ctx, q, "SELECT id,name,description FROM owner_contexts WHERE space_id=? AND merged_into IS NULL", args, func(row *sql.Rows) error {
		n := &areaNode{names: map[string]bool{}}
		if err := row.Scan(&n.ID, &n.Name, &n.Description); err != nil {
			return err
		}
		n.Kind = "owner"
		n.key = model.NormalizeContextName(n.Name)
		g.nodes[n.ID] = n
		g.ordered = append(g.ordered, n)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(g.ordered, func(i, j int) bool { return areaLess(g.ordered[i], g.ordered[j]) })
	err = graphRows(ctx, q, "SELECT context_id,normalized,label FROM owner_context_names WHERE space_id=? ORDER BY context_id,normalized", args, func(row *sql.Rows) error {
		var id, key, label string
		if err := row.Scan(&id, &key, &label); err != nil {
			return err
		}
		n := g.nodes[id]
		if n == nil {
			return model.ErrInvalid
		}
		n.names[key] = true
		if key != n.key {
			n.Aliases = append(n.Aliases, label)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = graphRows(ctx, q, "SELECT parent_id,child_id FROM area_edges WHERE space_id=? ORDER BY parent_id,child_id", args, func(row *sql.Rows) error {
		var parent, child string
		if err := row.Scan(&parent, &child); err != nil {
			return err
		}
		if g.nodes[child] == nil || g.nodes[parent] == nil {
			return model.ErrInvalid
		}
		g.nodes[child].ParentIDs = append(g.nodes[child].ParentIDs, parent)
		g.nodes[parent].children = append(g.nodes[parent].children, child)
		return nil
	})
	return g, err
}

func areaLess(a, b *areaNode) bool {
	if a.key == b.key {
		return a.ID < b.ID
	}
	return a.key < b.key
}

// Validate the resulting graph, including all inherited aliases after a merge.
// Kahn's algorithm visits each edge once regardless of the number of paths.
func (g *areaGraph) validate(ctx context.Context, edited string) error {
	type siblingName struct{ parent, name string }
	seen := map[siblingName]string{}
	degree := map[string]int{}
	var queue []string
	for _, n := range g.ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		parents := n.ParentIDs
		degree[n.ID] = len(parents)
		if len(parents) == 0 {
			queue = append(queue, n.ID)
			parents = []string{""}
		}
		for _, p := range parents {
			for key := range n.names {
				k := siblingName{p, key}
				if other, ok := seen[k]; ok {
					if other == edited {
						other = n.ID
					}
					return &model.AreaNameConflict{Candidate: &g.nodes[other].OwnerContext}
				}
				seen[k] = n.ID
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, child := range g.nodes[queue[i]].children {
			degree[child]--
			if degree[child] == 0 {
				queue = append(queue, child)
			}
		}
	}
	if len(queue) != len(g.nodes) {
		return model.ErrAreaCycle
	}
	return nil
}

type areaView struct {
	*areaGraph
	visible map[string]bool
	via     map[string]string // one predecessor on a shortest visible path
}

func (s *Store) viewAreas(ctx context.Context, g *areaGraph, auth model.Auth, space string) (*areaView, error) {
	v := &areaView{areaGraph: g, visible: map[string]bool{}, via: map[string]string{}}
	var level []*areaNode
	for _, n := range g.ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.authorizeArea(ctx, auth, space, policy.MemoryHistory, n.ID); err != nil {
			if errors.Is(err, model.ErrDenied) {
				continue
			}
			return nil, err
		}
		v.visible[n.ID] = true
		if len(n.ParentIDs) == 0 {
			v.via[n.ID] = ""
			level = append(level, n)
		}
	}
	for len(level) > 0 {
		var next []*areaNode
		for _, n := range level {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, child := range n.children {
				if _, seen := v.via[child]; !seen && v.visible[child] {
					v.via[child] = n.ID
					next = append(next, g.nodes[child])
				}
			}
		}
		sort.Slice(next, func(i, j int) bool { return areaLess(next[i], next[j]) })
		level = next
	}
	return v, nil
}

func (v *areaView) summary(id string) model.OwnerContext {
	x := v.nodes[id].OwnerContext
	x.ParentIDs = nil
	for _, p := range v.nodes[id].ParentIDs {
		if v.visible[p] {
			x.ParentIDs = append(x.ParentIDs, p)
		}
	}
	x.PrimaryParentID = v.via[id]
	return x
}

func (v *areaView) info(id string) model.OwnerContext {
	x := v.summary(id)
	if _, ok := v.via[id]; ok {
		for current := id; current != ""; current = v.via[current] {
			x.Path = append(x.Path, v.nodes[current].Name)
		}
		slices.Reverse(x.Path)
	}
	return x
}

func (v *areaView) follow(ctx context.Context, path []string) (string, error) {
	var id string
	for i, segment := range path {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		key := model.NormalizeContextName(segment)
		var next string
		if i == 0 {
			for _, n := range v.ordered {
				if len(n.ParentIDs) == 0 && v.visible[n.ID] && n.names[key] {
					next = n.ID
					break
				}
			}
		} else {
			for _, child := range v.nodes[id].children {
				if v.visible[child] && v.nodes[child].names[key] {
					next = child
					break
				}
			}
		}
		if next == "" {
			return "", nil
		}
		id = next
	}
	return id, nil
}

func fuzzyAreaMatch(n *areaNode, words []string) bool {
	for label := range n.names {
		for _, word := range words {
			if strings.Contains(label, word) || strings.Contains(word, label) {
				return true
			}
		}
	}
	return false
}

func (v *areaView) lookup(ctx context.Context, reader string, r model.ContextLookup) (model.ContextMatches, error) {
	out := model.ContextMatches{Candidates: []model.OwnerContext{}}
	id := r.ID
	if len(r.Path) > 0 {
		var err error
		id, err = v.follow(ctx, r.Path)
		if err != nil || id == "" {
			return out, err
		}
	}
	if id != "" {
		if !v.visible[id] {
			return out, model.ErrDenied
		}
		exact := v.info(id)
		out.Exact = &exact
		return out, nil
	}
	key := model.NormalizeContextName(r.Name)
	var exact, partial []string
	words := strings.Fields(key)
	var significant []string
	for _, w := range words {
		if utf8.RuneCountInString(w) >= 3 {
			significant = append(significant, w)
		}
	}
	if len(significant) > 0 {
		words = significant
	}
	for _, n := range v.ordered {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !v.visible[n.ID] {
			continue
		}
		if n.names[key] {
			exact = append(exact, n.ID)
		} else if key == "" || fuzzyAreaMatch(n, words) {
			partial = append(partial, n.ID)
		}
	}
	if len(exact) == 1 {
		x := v.info(exact[0])
		out.Exact = &x
		return out, nil
	}
	ids := partial
	if len(exact) > 0 {
		ids = exact
	}
	limit := r.Limit
	if limit == 0 {
		limit = 12
	}
	start := 0
	if r.AfterID != "" {
		i := slices.Index(ids, r.AfterID)
		if i < 0 {
			return out, model.InvalidField("refresh context_find before continuing with after_id")
		}
		start = i + 1
	}
	if r.Name == "" && (len(ids)-start > limit || r.Cursor != "") {
		// Every visible path is determined by primary parents and reachable
		// roots. Hash these once instead of expanding every path of a deep DAG.
		summaries := make([]model.OwnerContext, 0, len(ids))
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			x := v.summary(id)
			if parent, reachable := v.via[id]; reachable && parent == "" {
				x.Path = []string{x.Name}
			}
			summaries = append(summaries, x)
		}
		cursor := r.Cursor
		r.Cursor = ""
		r.Limit = limit
		r.AfterID = ""
		offset, prefix, err := areaPage(reader, r, summaries, cursor, len(ids))
		if err != nil {
			return out, err
		}
		if cursor != "" {
			start = offset
		}
		out.NextCursor = areaContinuation(prefix, start+limit, len(ids))
	}
	ids = ids[start:]
	if len(ids) > limit {
		ids = ids[:limit]
		if r.Name != "" {
			out.NextAfter = ids[limit-1]
		}
	}
	for _, id := range ids {
		out.Candidates = append(out.Candidates, v.info(id))
	}
	return out, nil
}

// authorizeArea hides every area that is not in auth.Areas, then asks the policy
// gate as before. A nil set means no limit; an empty ID is never in a set.
func (s *Store) authorizeArea(ctx context.Context, auth model.Auth, space string, op policy.Operation, id string) error {
	if _, ok := auth.Areas[id]; auth.Areas != nil && !ok {
		return model.ErrDenied
	}
	return s.authorize(ctx, auth, space, op, id)
}

// openAreas expands auth.Areas against the area graph read from q, the same
// snapshot the caller reads its data from. Merged and unknown IDs drop out.
func (s *Store) openAreas(ctx context.Context, q querier, auth model.Auth, space string) (model.Auth, error) {
	if auth.Areas == nil {
		return auth, nil
	}
	g, err := readAreaGraph(ctx, q, space)
	if err != nil {
		return auth, err
	}
	open := map[string]bool{}
	var add func(id string, nested bool)
	add = func(id string, nested bool) {
		if prev, seen := open[id]; seen && (prev || !nested) {
			return
		}
		open[id] = nested
		if nested {
			for _, child := range g.nodes[id].children {
				add(child, true)
			}
		}
	}
	for id, nested := range auth.Areas {
		if g.nodes[id] != nil {
			add(id, nested)
		}
	}
	auth.Areas = open
	return auth, nil
}
