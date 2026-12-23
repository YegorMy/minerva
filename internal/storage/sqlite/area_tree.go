package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (s *ReadStore) AreaTree(ctx context.Context, auth model.Auth, r model.AreaTreeRequest) (model.AreaTreeResult, error) {
	return s.st.AreaTree(ctx, auth, r)
}

func (s *Store) AreaTree(ctx context.Context, auth model.Auth, r model.AreaTreeRequest) (model.AreaTreeResult, error) {
	if err := r.Validate(); err != nil {
		return model.AreaTreeResult{}, err
	}
	if r.View == "" {
		r.View = "neighbors"
	}
	if r.Limit == 0 {
		r.Limit = 12
	}
	out := model.AreaTreeResult{View: r.View, Parents: []model.AreaNeighbor{}, Children: []model.AreaNeighbor{}, Items: []model.AreaItem{}}
	err := s.readerSnapshot(ctx, func(q querier) error {
		auth, err := s.openAreas(ctx, q, auth, r.SpaceID)
		if err != nil {
			return err
		}
		id, err := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, r.AreaID, policy.MemoryHistory)
		if err != nil {
			return err
		}
		out.AreaID = id
		if r.View == "items" {
			var rows []model.AreaItem
			err := s.areaContents(ctx, q, auth, r.SpaceID, []string{id}, func(item model.AreaItem, pinned bool) {
				rows = append(rows, item)
			})
			if err != nil {
				return err
			}
			slices.SortFunc(rows, func(a, b model.AreaItem) int {
				if a.Kind != b.Kind {
					return strings.Compare(a.Kind, b.Kind)
				}
				return strings.Compare(a.ID, b.ID)
			})
			keys := make([][3]string, len(rows))
			for i, row := range rows {
				keys[i] = [3]string{row.Kind, row.ID, row.Title}
			}
			start, prefix, err := treePage(auth.Principal, r, keys, len(rows))
			if err != nil {
				return err
			}
			end := min(start+r.Limit, len(rows))
			for i := start; i < end; i++ {
				row := &rows[i]
				row.Placement, err = s.itemPlacement(ctx, q, auth, r.SpaceID, row.Kind, row.ID, id)
				if err != nil {
					return err
				}
				row.Tags, err = s.objectTagNames(ctx, q, auth, r.SpaceID, row.Kind, row.ID)
				if err != nil {
					return err
				}
			}
			out.Items = append(out.Items, rows[start:end]...)
			out.NextCursor = areaContinuation(prefix, end, len(rows))
			return nil
		}
		return s.areaNeighbors(ctx, q, auth, r, &out)
	})
	if err != nil {
		return model.AreaTreeResult{}, err
	}
	return out, nil
}

func treePage(reader string, r model.AreaTreeRequest, rows any, total int) (int, string, error) {
	cursor := r.Cursor
	r.Cursor = ""
	return areaPage(reader, r, rows, cursor, total)
}

// Enumerate only records in the requested homes (including their old merged IDs).
// Use the same current-head and evidence checks as task_list before counting or paging.
func (s *Store) areaContents(ctx context.Context, q querier, auth model.Auth, space string, homes []string, visit func(model.AreaItem, bool)) error {
	if len(homes) == 0 {
		return nil
	}
	raw, err := json.Marshal(homes)
	if err != nil {
		return err
	}
	where := ` AND n.context_id IN (SELECT id FROM owner_contexts WHERE space_id=?
		AND coalesce(merged_into,id) IN (SELECT value FROM json_each(?)))`
	heads, err := activeNoteHeads(ctx, q, space, where, space, string(raw))
	if err != nil {
		return err
	}
	for _, h := range heads {
		b, err := s.visibleNote(ctx, q, auth, space, h)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		kind := "note"
		if model.TaskKind(b.RecordKind) {
			kind = "task"
		}
		visit(areaItem(kind, h.ref.ID, b.Statement, h.project), b.Note.Pinned)
	}
	return graphRows(ctx, q, `SELECT n.id,n.context_id,v.title`+projectHeads+
		` WHERE n.space_id=? AND n.context_id IN (SELECT value FROM json_each(?)) AND v.state='published'`,
		[]any{space, string(raw)}, func(row *sql.Rows) error {
			var id, home, title string
			if err := row.Scan(&id, &home, &title); err != nil {
				return err
			}
			err := s.authorize(ctx, auth, space, policy.MemoryHistory, id)
			if errors.Is(err, model.ErrDenied) {
				return nil
			}
			if err != nil {
				return err
			}
			visit(areaItem("project_note", id, title, home), false)
			return nil
		})
}

func areaItem(kind, id, title, home string) model.AreaItem {
	return model.AreaItem{Kind: kind, ID: id, Title: areaLine(title, 160), Placement: model.AreaPlacement{AreaID: home}, Tags: []string{}}
}

func areaLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes-1]) + "…"
}

type areaRelation struct {
	Parent bool
	Row    model.AreaNeighbor
}

func (s *Store) areaNeighbors(ctx context.Context, q querier, auth model.Auth, r model.AreaTreeRequest, out *model.AreaTreeResult) error {
	// Only adjacent areas are needed; order each direction independently.
	const neighbors = `WITH adjacent(id,parent) AS (
		SELECT parent_id,1 FROM area_edges WHERE space_id=? AND child_id=?
		UNION ALL SELECT child_id,0 FROM area_edges WHERE space_id=? AND parent_id=?)
		SELECT c.id,c.name,c.description,a.parent FROM adjacent a JOIN owner_contexts c ON c.id=a.id`
	var parents, children []*areaRelation
	err := graphRows(ctx, q, neighbors, []any{r.SpaceID, out.AreaID, r.SpaceID, out.AreaID}, func(row *sql.Rows) error {
		n := &areaRelation{}
		if err := row.Scan(&n.Row.ID, &n.Row.Name, &n.Row.Description, &n.Parent); err != nil {
			return err
		}
		err := s.authorizeArea(ctx, auth, r.SpaceID, policy.MemoryHistory, n.Row.ID)
		if errors.Is(err, model.ErrDenied) {
			return nil
		}
		if err != nil {
			return err
		}
		n.Row.Description = strings.Join(strings.Fields(n.Row.Description), " ")
		n.Row.Tags = []string{}
		if n.Parent {
			parents = append(parents, n)
		} else {
			children = append(children, n)
		}
		return nil
	})
	if err != nil {
		return err
	}
	order := func(a, b *areaRelation) int {
		if cmp := strings.Compare(model.NormalizeContextName(a.Row.Name), model.NormalizeContextName(b.Row.Name)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Row.ID, b.Row.ID)
	}
	slices.SortFunc(parents, order)
	slices.SortFunc(children, order)
	var rows []*areaRelation
	for i := 0; i < max(len(parents), len(children)); i++ {
		if i < len(parents) {
			rows = append(rows, parents[i])
		}
		if i < len(children) {
			rows = append(rows, children[i])
		}
	}
	var name string
	if err := q.QueryRowContext(ctx, "SELECT name FROM owner_contexts WHERE id=?", out.AreaID).Scan(&name); err != nil {
		return err
	}
	// Only identity and displayed metadata affect the order and membership of these pages.
	type neighborKey struct {
		Parent                bool
		ID, Name, Description string
	}
	keys := make([]neighborKey, 0, len(rows))
	for _, n := range rows {
		keys = append(keys, neighborKey{Parent: n.Parent, ID: n.Row.ID, Name: n.Row.Name, Description: n.Row.Description})
	}
	start, prefix, err := treePage(auth.Principal, r, []any{name, keys}, len(rows))
	if err != nil {
		return err
	}
	// Read direct counts for this page on the same snapshot.
	page := rows[start:min(start+r.Limit, len(rows))]
	homes := make([]string, 0, len(page))
	byID := make(map[string]*areaRelation, len(page))
	for _, n := range page {
		n.Row.Tags, err = s.objectTagNames(ctx, q, auth, r.SpaceID, "area", n.Row.ID)
		if err != nil {
			return err
		}
		homes = append(homes, n.Row.ID)
		byID[n.Row.ID] = n
	}
	err = s.areaContents(ctx, q, auth, r.SpaceID, homes, func(item model.AreaItem, pinned bool) {
		row := &byID[item.Placement.AreaID].Row
		switch item.Kind {
		case "task":
			row.OpenTasks++
		case "note":
			row.Notes++
			row.HasMemo = row.HasMemo || pinned
		case "project_note":
			row.PublishedProjectNotes++
		}
	})
	if err != nil {
		return err
	}
	renderAreaPage(out, rows, start, r.Limit, prefix, name)
	return nil
}

const areaBlockTokens = 1000

// The two directions share one interleaved cursor. Charge the headings
// and the actual continuation against the same 3-runes-per-token memo estimate.
func renderAreaPage(out *model.AreaTreeResult, rows []*areaRelation, start, limit int, prefix, name string) {
	var parents, children []string
	block := func(next string) string {
		lines := []string{"Areas around «" + name + "»", "Parent areas"}
		if len(parents) == 0 {
			lines = append(lines, "• None on this page.")
		} else {
			lines = append(lines, parents...)
		}
		lines = append(lines, "Child areas")
		if len(children) == 0 {
			lines = append(lines, "• None on this page.")
		} else {
			lines = append(lines, children...)
		}
		if next != "" {
			lines = append(lines, "More in area_tree, cursor "+next)
		}
		return strings.Join(lines, "\n")
	}
	out.Block = block("")
	for i := start; i < min(len(rows), start+limit); i++ {
		n := rows[i]
		memo := ""
		if n.Row.HasMemo {
			memo = " · has a memo"
		}
		line := fmt.Sprintf("• %s · open tasks %d · notes %d · published project notes %d%s", n.Row.Name, n.Row.OpenTasks, n.Row.Notes, n.Row.PublishedProjectNotes, memo)
		if n.Row.Description != "" {
			line += " · " + areaLine(n.Row.Description, 160)
		}
		if len(n.Row.Tags) > 0 {
			line += " · " + areaLine(strings.Join(n.Row.Tags, ", "), 70)
		}
		if n.Parent {
			parents = append(parents, line)
		} else {
			children = append(children, line)
		}
		next := areaContinuation(prefix, i+1, len(rows))
		candidate := block(next)
		if utf8.RuneCountInString(candidate) > 3*areaBlockTokens {
			break
		}
		out.Block, out.NextCursor = candidate, next
		if n.Parent {
			out.Parents = append(out.Parents, n.Row)
		} else {
			out.Children = append(out.Children, n.Row)
		}
	}
}
