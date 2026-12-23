package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (c *wctx) tagObject(ctx context.Context, kind, id string) (tagObject, error) {
	var o tagObject
	switch kind {
	case "area":
		home, err := c.s.authorizedOwnerContext(ctx, c.tx, c.auth, c.space, id, policy.MemoryHistory)
		if errors.Is(err, model.ErrDenied) {
			return o, model.ErrNotFound
		}
		if err != nil {
			return o, err
		}
		o.Home = home
		err = c.tx.QueryRowContext(ctx, "SELECT name FROM owner_contexts WHERE id=?", home).Scan(&o.Title)
		return o, err
	case "conversation":
		if err := c.s.authorize(ctx, c.auth, c.space, policy.SourceRead, id); err != nil {
			if errors.Is(err, model.ErrDenied) {
				return o, model.ErrNotFound
			}
			return o, err
		}
		err := c.tx.QueryRowContext(ctx, "SELECT title FROM conversations WHERE space_id=? AND id=? AND deleted=0", c.space, id).Scan(&o.Title)
		if errors.Is(err, sql.ErrNoRows) {
			err = model.ErrNotFound
		}
		return o, err
	default:
		return c.visibleItem(ctx, kind, id)
	}
}

// Reuse the same marked-area and evidence rules as the original conversation tools.
func (c *wctx) conversationBinding(ctx context.Context, id, requested string) (string, error) {
	if requested != "" {
		area, err := c.s.authorizedOwnerContext(ctx, c.tx, c.auth, c.space, requested, policy.MemoryHistory)
		if err != nil {
			return "", err
		}
		return area, c.s.checkConversationTagBinding(ctx, c.tx, c.auth, c.space, area, id)
	}
	var area string
	err := graphRows(ctx, c.tx, "SELECT coalesce(c.merged_into,c.id),m.event_id"+markFrom+
		"WHERE m.space_id=? AND m.conversation_id=? AND "+liveConversationMark, []any{c.space, id}, func(row *sql.Rows) error {
		var candidate, event string
		if err := row.Scan(&candidate, &event); err != nil {
			return err
		}
		if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, candidate); err != nil {
			if errors.Is(err, model.ErrDenied) {
				return nil
			}
			return err
		}
		hidden, err := c.s.gateDenied(ctx, c.auth, c.space, event)
		if err != nil || hidden {
			return err
		}
		if area != "" && area != candidate {
			return model.InvalidField("multiple marked areas: pass context_id to choose the conversation binding")
		}
		area = candidate
		return nil
	})
	if err == nil && area == "" {
		err = model.ErrConversationTagNeedsBinding
	}
	return area, err
}

func (c *wctx) visibleBinding(ctx context.Context, kind, id, home string) (bool, error) {
	if home == "" {
		return true, nil
	}
	if _, err := c.s.authorizedOwnerContext(ctx, c.tx, c.auth, c.space, home, policy.MemoryHistory); err != nil {
		if errors.Is(err, model.ErrDenied) {
			return false, nil
		}
		return false, err
	}
	if kind == "conversation" {
		err := c.s.checkConversationTagBinding(ctx, c.tx, c.auth, c.space, home, id)
		if errors.Is(err, model.ErrConversationTagNeedsBinding) || errors.Is(err, model.ErrDenied) {
			return false, nil
		}
		return err == nil, err
	}
	return true, nil
}

func (s *Store) objectTagNames(ctx context.Context, q querier, auth model.Auth, space, kind, id string) ([]string, error) {
	names := []string{}
	c := wctx{s: s, tx: q, auth: auth, space: space}
	var last string
	err := graphRows(ctx, q, `SELECT t.id,t.name,m.binding_area FROM space_tag_members m JOIN space_tags t ON t.id=m.tag_id
 WHERE m.space_id=? AND m.kind=? AND m.item_id=? ORDER BY t.normalized,t.id`, []any{space, kind, id}, func(row *sql.Rows) error {
		var key, name, home string
		if err := row.Scan(&key, &name, &home); err != nil {
			return err
		}
		if key == last {
			return nil
		}
		visible, err := c.visibleBinding(ctx, kind, id, home)
		if visible {
			names = append(names, name)
			last = key
		}
		return err
	})
	return names, err
}

func (s *Store) FindTags(ctx context.Context, auth model.Auth, r model.TagFind) (model.TagPage, error) {
	out := model.TagPage{Items: []model.TaggedObject{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 12
	}
	err := s.readerSnapshot(ctx, func(q querier) error {
		c := wctx{s: s, tx: q, auth: auth, space: r.SpaceID}
		var tagID string
		col, key := "normalized", model.NormalizeContextName(r.Tag)
		if r.TagID != "" {
			col, key = "id", r.TagID
		}
		err := q.QueryRowContext(ctx, "SELECT id FROM space_tags WHERE space_id=? AND "+col+"=?", r.SpaceID, key).Scan(&tagID)
		if errors.Is(err, sql.ErrNoRows) && r.TagID != "" {
			// A legacy ID names a word through its area. After a merge, the
			// surviving definition supplies the current word, even after a rename.
			var area string
			err = q.QueryRowContext(ctx, `SELECT t.id, original.context_id FROM task_tags original
 JOIN task_tags current ON current.id=coalesce(original.merged_into,original.id) AND current.space_id=original.space_id
 JOIN space_tags t ON t.space_id=current.space_id AND t.normalized=current.normalized
 WHERE original.space_id=? AND original.id=?`, r.SpaceID, r.TagID).Scan(&tagID, &area)
			if err == nil {
				_, err = s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, area, policy.MemoryHistory)
				if errors.Is(err, model.ErrDenied) {
					tagID, err = "", nil
				}
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var visible []model.TaggedObject
		err = graphRows(ctx, q, "SELECT kind,item_id,binding_area FROM space_tag_members WHERE space_id=? AND tag_id=? ORDER BY kind,item_id", []any{r.SpaceID, tagID}, func(row *sql.Rows) error {
			var kind, id, home string
			if err := row.Scan(&kind, &id, &home); err != nil {
				return err
			}
			if n := len(visible); n > 0 && visible[n-1].Kind == kind && visible[n-1].ID == id {
				return nil
			}
			ok, err := c.visibleBinding(ctx, kind, id, home)
			if err != nil || !ok {
				return err
			}
			obj, err := c.tagObject(ctx, kind, id)
			if errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) {
				return nil
			}
			if err != nil {
				return err
			}
			visible = append(visible, model.TaggedObject{Kind: kind, ID: id, Title: areaLine(obj.Title, 160)})
			return nil
		})
		if err != nil {
			return err
		}
		cursor := r.Cursor
		r.Cursor = ""
		start, prefix, err := areaPage(auth.Principal, r, visible, cursor, len(visible))
		if err != nil {
			return err
		}
		end := min(start+r.Limit, len(visible))
		out.Items = append(out.Items, visible[start:end]...)
		out.Total = len(visible)
		if out.Total > 0 {
			out.TagID = tagID
		}
		out.NextCursor = areaContinuation(prefix, end, out.Total)
		return nil
	})
	if err != nil {
		return model.TagPage{}, err
	}
	return out, nil
}

func (s *ReadStore) FindTags(ctx context.Context, auth model.Auth, r model.TagFind) (model.TagPage, error) {
	return s.st.FindTags(ctx, auth, r)
}

func localTag(ctx context.Context, q querier, space, home, name string) (string, error) {
	key := model.NormalizeContextName(name)
	_, err := q.ExecContext(ctx, `INSERT INTO task_tags(id,space_id,context_id,name,normalized,description) VALUES(?,?,?,?,?,'')
 ON CONFLICT(space_id,context_id,normalized) DO NOTHING`, app.NewID("tag"), space, home, name, key)
	if err != nil {
		return "", err
	}
	var id string
	err = q.QueryRowContext(ctx, "SELECT id FROM task_tags WHERE space_id=? AND context_id=? AND normalized=?", space, home, key).Scan(&id)
	return id, err
}

// The local ID preserves which area's word a historical client assigned. Both APIs
// change the same membership and append provenance only when membership changes.
func changeLocalTag(ctx context.Context, q querier, space, kind, id, local, op, actor string, basis *model.TaskSourceChoice) (bool, error) {
	var stmt string
	if kind == "task" {
		stmt = "DELETE FROM current_task_tags WHERE item_id=? AND local_id=?"
		if op == "tag" {
			stmt = "INSERT OR IGNORE INTO current_task_tags(item_id,local_id) VALUES(?,?)"
		}
	} else {
		stmt = "DELETE FROM conversation_tags WHERE conversation_id=? AND tag_id=? AND space_id=?"
		if op == "tag" {
			stmt = "INSERT OR IGNORE INTO conversation_tags(conversation_id,tag_id,space_id) VALUES(?,?,?)"
		}
	}
	args := []any{id, local}
	if kind == "conversation" {
		args = append(args, space)
	}
	res, err := q.ExecContext(ctx, stmt, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n == 0 || err != nil {
		return false, err
	}
	raw, err := json.Marshal(basis)
	if err != nil {
		return false, err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO tag_changes(tag_id,kind,item_id,binding_area,op,actor,basis)
 SELECT t.id,?,?,l.context_id,?,nullif(?,''),nullif(?,'null') FROM task_tags l JOIN space_tags t ON t.space_id=l.space_id AND t.normalized=l.normalized
 WHERE l.id=? AND l.space_id=?`, kind, id, op, actor, string(raw), local, space)
	return true, err
}

func (c *wctx) editTagMembership(ctx context.Context, r model.TagEdit, home string, out *model.TagReceipt) error {
	if out.TagID == "" {
		return nil
	}
	if r.Kind == "task" || r.Kind == "conversation" {
		var existing []string
		err := graphRows(ctx, c.tx, `SELECT local_id,binding_area FROM space_tag_members WHERE space_id=? AND kind=? AND item_id=? AND tag_id=?`, []any{c.space, r.Kind, r.ID, out.TagID}, func(row *sql.Rows) error {
			var local, binding string
			if err := row.Scan(&local, &binding); err != nil {
				return err
			}
			if r.Kind == "conversation" && binding != home {
				return nil
			}
			visible, err := c.visibleBinding(ctx, r.Kind, r.ID, binding)
			if visible {
				existing = append(existing, local)
			}
			return err
		})
		if err != nil {
			return err
		}
		if r.Op == "tag" {
			if len(existing) > 0 {
				return nil
			}
			local, err := localTag(ctx, c.tx, c.space, home, out.Tag)
			if err != nil {
				return err
			}
			existing = []string{local}
		}
		for _, local := range existing {
			changed, err := changeLocalTag(ctx, c.tx, c.space, r.Kind, r.ID, local, r.Op, c.auth.Principal, &out.Basis)
			if err != nil {
				return err
			}
			out.Changed = out.Changed || changed
		}
		return nil
	}
	stmt := "DELETE FROM object_tags WHERE tag_id=? AND kind=? AND item_id=?"
	if r.Op == "tag" {
		stmt = "INSERT OR IGNORE INTO object_tags(tag_id,kind,item_id) VALUES(?,?,?)"
	}
	res, err := c.tx.ExecContext(ctx, stmt, out.TagID, r.Kind, r.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	out.Changed = true
	raw, err := json.Marshal(out.Basis)
	if err != nil {
		return err
	}
	_, err = c.tx.ExecContext(ctx, "INSERT INTO tag_changes(tag_id,kind,item_id,op,actor,basis) VALUES(?,?,?,?,?,?)", out.TagID, r.Kind, r.ID, r.Op, c.auth.Principal, string(raw))
	return err
}

func (s *Store) EditTag(ctx context.Context, auth model.Auth, r model.TagEdit) (model.TagReceipt, error) {
	var out model.TagReceipt
	if err := r.Validate(); err != nil {
		return out, err
	}
	r.Tag = strings.TrimSpace(r.Tag)
	args := r
	args.SessionID = ""
	hash, err := schemeDigest("tag.edit.v1", args)
	if err != nil {
		return out, err
	}
	err = s.txn(ctx, "tag.edit", func(q querier) error {
		c := wctx{s: s, tx: q, auth: auth, space: r.SpaceID}
		obj, err := c.tagObject(ctx, r.Kind, r.ID)
		if err != nil {
			return err
		}
		if r.Kind == "area" {
			r.ID = obj.Home
		}
		var saved, raw string
		err = q.QueryRowContext(ctx, "SELECT digest,receipt FROM tag_requests WHERE space_id=? AND actor=? AND request_id=?", r.SpaceID, auth.Principal, r.RequestID).Scan(&saved, &raw)
		if err == nil {
			if saved != hash {
				return model.ErrRequestReused
			}
			if err := json.Unmarshal([]byte(raw), &out); err != nil {
				return err
			}
			if r.Kind == "conversation" {
				if _, err := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, out.ContextID, policy.MemoryHistory); err != nil {
					return err
				}
			}
			return c.checkPlacementRef(ctx, out.Basis.Ref)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if r.Kind == "conversation" {
			obj.Home, err = c.conversationBinding(ctx, r.ID, r.ContextID)
			if err != nil {
				return err
			}
		}
		// A retained area ID and its canonical destination can have different permissions.
		alias := ""
		if r.Kind == "area" {
			alias = args.ID
		} else if r.Kind == "conversation" {
			alias = r.ContextID
		}
		if alias != "" && alias != obj.Home {
			if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, alias); err != nil {
				return err
			}
		}
		if err := c.mayWriteItem(ctx, r.ID, obj); err != nil {
			return err
		}
		basis, err := c.placementBasis(ctx, r.Source)
		if err != nil {
			return err
		}
		out = model.TagReceipt{Op: r.Op, Kind: r.Kind, ID: r.ID, Tag: r.Tag, Actor: auth.Principal, RequestID: r.RequestID, Basis: basis}
		if r.Kind == "conversation" {
			out.ContextID = obj.Home
		}
		norm := model.NormalizeContextName(r.Tag)
		if r.Op == "tag" {
			_, err = q.ExecContext(ctx, `INSERT INTO space_tags(space_id,normalized,name) VALUES(?,?,?) ON CONFLICT(space_id,normalized) DO NOTHING`, r.SpaceID, norm, r.Tag)
			if err != nil {
				return err
			}
		}
		err = q.QueryRowContext(ctx, "SELECT id,name FROM space_tags WHERE space_id=? AND normalized=?", r.SpaceID, norm).Scan(&out.TagID, &out.Tag)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err = c.editTagMembership(ctx, r, obj.Home, &out); err != nil {
			return err
		}
		if r.Op == "untag" && !out.Changed {
			out.TagID, out.Tag = "", r.Tag
		}
		result, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, "INSERT INTO tag_requests(space_id,actor,request_id,digest,receipt) VALUES(?,?,?,?,?)", r.SpaceID, auth.Principal, r.RequestID, hash, string(result))
		return err
	})
	if err != nil {
		return model.TagReceipt{}, err
	}
	return out, nil
}
