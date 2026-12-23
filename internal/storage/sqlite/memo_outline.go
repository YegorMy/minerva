package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

// Parents reached by a shorter visible route are already in seen. Each sorted
// level fixes the display order independently of the number of paths.
func (v *areaView) memoAreas(ctx context.Context, active string) ([]string, error) {
	seen := map[string]bool{active: true}
	ids := []string{active}
	for start := 0; start < len(ids); {
		end := len(ids)
		for _, id := range ids[start:end] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, p := range v.nodes[id].ParentIDs {
				if v.visible[p] && !seen[p] {
					seen[p] = true
					ids = append(ids, p)
				}
			}
		}
		slices.SortFunc(ids[end:], func(a, b string) int {
			if c := strings.Compare(v.nodes[a].key, v.nodes[b].key); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
		start = end
	}
	return ids, nil
}

func (s *Store) readMemoOutline(ctx context.Context, q querier, auth model.Auth, r model.MemoRequest, v *areaView, active string, out *model.MemoResult) error {
	areas, err := v.memoAreas(ctx, active)
	if err != nil {
		return err
	}
	// Scan pins once for all ancestors, including empty ones, on this snapshot.
	raw, err := json.Marshal(areas[1:])
	if err != nil {
		return err
	}
	var heads []noteHead
	err = graphRows(ctx, q, `SELECT b.id,b.current_revision,coalesce(c.merged_into,c.id)
		FROM memo_pins p JOIN beliefs b ON b.id=p.belief_id JOIN context_notes n ON n.belief_id=b.id
		JOIN owner_contexts c ON c.id=n.context_id WHERE p.space_id=? AND b.quarantined=0
		AND coalesce(c.merged_into,c.id) IN (SELECT value FROM json_each(?)) ORDER BY b.id`, []any{r.SpaceID, string(raw)}, func(row *sql.Rows) error {
		h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief}}
		if err := row.Scan(&h.ref.ID, &h.ref.Revision, &h.project); err != nil {
			return err
		}
		heads = append(heads, h)
		return nil
	})
	if err != nil {
		return err
	}
	byHome := make(map[string][]model.MemoHeading)
	for _, h := range heads {
		b, err := s.visibleNote(ctx, q, auth, r.SpaceID, h)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		line, _, _ := strings.Cut(b.Statement, "\n")
		title := areaLine(line, 160)
		byHome[h.project] = append(byHome[h.project], model.MemoHeading{
			MemoHead: model.MemoHead{ContextID: h.project, NoteID: h.ref.ID, Revision: h.ref.Revision}, Title: title})
	}
	if r.View == "window" {
		out.OutlineHeads = []model.MemoHead{}
		out.SurfaceContextIDs = areas
	}
	var rows []model.MemoHeading
	for _, id := range areas[1:] {
		entries := byHome[id]
		if len(entries) == 0 {
			continue
		}
		path := v.info(id).Path
		for _, e := range entries {
			e.Path = path
			e.Name = v.nodes[id].Name
			rows = append(rows, e)
			if r.View == "window" {
				out.OutlineHeads = append(out.OutlineHeads, e.MemoHead)
			}
		}
	}

	start, prefix, err := areaPage(auth.Principal, []string{"memo_outline", r.SpaceID, active}, rows, r.Cursor, len(rows))
	if err != nil {
		return err
	}
	known := map[model.MemoHead]bool{}
	if r.KnownOutline != nil {
		for _, head := range *r.KnownOutline {
			known[head] = true
		}
	}
	out.AncestorOutline = outlinePage(rows, start, prefix, known)
	return nil
}

const memoMore = "\nMore: memory_memo with the same area, view=outline and cursor="

const memoOutlineIntro = "Memos above. If the work touches one of these areas, open its memo: the rules are there. Pass the selector from the heading to memory_memo."

func outlinePage(rows []model.MemoHeading, start int, prefix string, known map[model.MemoHead]bool) *model.MemoOutline {
	page := &model.MemoOutline{Entries: []model.MemoHeading{}}
	var pending []int
	for i := start; i < len(rows); i++ {
		if !known[rows[i].MemoHead] {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return page
	}
	text, last := memoOutlineIntro, ""
	for pos, i := range pending {
		e := rows[i]
		more, cursor := "", ""
		if pos+1 < len(pending) {
			cursor = areaContinuation(prefix, pending[pos+1], len(rows))
			more = memoMore + cursor
		}
		line := "\n• " + e.Title
		if e.ContextID != last {
			var path strings.Builder
			encoder := json.NewEncoder(&path)
			encoder.SetEscapeHTML(false)
			_ = encoder.Encode(e.Path)
			heading := "\npath=" + strings.TrimSuffix(path.String(), "\n")
			if len(e.Path) == 0 || utf8.RuneCountInString(memoOutlineIntro+heading+line+more) > 3*areaBlockTokens {
				heading = "\n" + e.Name + " · context_id=" + e.ContextID
			}
			line = heading + line
		}
		if utf8.RuneCountInString(text+line+more) > 3*areaBlockTokens {
			break
		}
		text += line
		page.Block = text + more
		page.NextCursor = cursor
		page.Entries = append(page.Entries, e)
		last = e.ContextID
	}
	return page
}
