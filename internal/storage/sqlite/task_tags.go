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

func (s *Store) WriteTaskTag(ctx context.Context, auth model.Auth, r model.TaskTagWrite) (model.TaskTag, error) {
	var tag model.TaskTag
	if err := r.Validate(); err != nil {
		return tag, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return tag, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return tag, err
	}
	defer tx.Rollback()
	project, err := s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryWrite)
	if err != nil {
		return tag, err
	}
	name, key := strings.TrimSpace(r.Name), model.NormalizeContextName(r.Name)
	err = tx.QueryRowContext(ctx, "SELECT id,context_id,name,description FROM task_tags WHERE space_id=? AND context_id=? AND normalized=?", r.SpaceID, project, key).Scan(&tag.ID, &tag.ContextID, &tag.Name, &tag.Description)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return tag, err
	}
	if r.ID != "" {
		r.ID, err = canonicalTaskTag(ctx, tx, r.SpaceID, r.ID)
		if err != nil {
			return tag, err
		}
	}
	if r.Action == "create" {
		if tag.ID != "" {
			return tag, nil
		}
		tag = model.TaskTag{ID: app.NewID("tag"), ContextID: project, Name: name}
		if r.Description != nil {
			tag.Description = *r.Description
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO task_tags(id,space_id,context_id,name,normalized,description) VALUES(?,?,?,?,?,?)", tag.ID, r.SpaceID, project, name, key, tag.Description)
	} else {
		if tag.ID != "" && tag.ID != r.ID {
			return model.TaskTag{}, model.ErrTaskTagNameConflict
		}
		var old string
		if err := tx.QueryRowContext(ctx, "SELECT normalized FROM task_tags WHERE id=? AND context_id=? AND space_id=?", r.ID, project, r.SpaceID).Scan(&old); errors.Is(err, sql.ErrNoRows) {
			return tag, model.ErrNotFound
		} else if err != nil {
			return tag, err
		}
		if old != key {
			if err := auditLocalTagRename(ctx, tx, r.ID, auth.Principal, "untag"); err != nil {
				return tag, err
			}
		}
		err = tx.QueryRowContext(ctx, `UPDATE task_tags SET name=?,normalized=?,description=coalesce(?,description)
			WHERE id=? AND space_id=? AND context_id=? RETURNING id,context_id,name,description`, name, key, r.Description, r.ID, r.SpaceID, project).Scan(&tag.ID, &tag.ContextID, &tag.Name, &tag.Description)
		if errors.Is(err, sql.ErrNoRows) {
			return model.TaskTag{}, model.ErrNotFound
		}
		if err == nil && old != key {
			err = auditLocalTagRename(ctx, tx, r.ID, auth.Principal, "tag")
		}
	}
	if err != nil {
		return model.TaskTag{}, err
	}
	target, err := json.Marshal([2]string{r.SessionID, tag.ID})
	if err != nil {
		return model.TaskTag{}, err
	}
	if err = audit(ctx, tx, auth.Principal, "task_tag."+r.Action, string(target)); err != nil {
		return model.TaskTag{}, err
	}
	return tag, tx.Commit()
}

func (s *Store) authorizedOwnerContext(ctx context.Context, q querier, auth model.Auth, space, id string, op policy.Operation) (string, error) {
	if err := s.authorizeArea(ctx, auth, space, op, id); err != nil {
		return "", err
	}
	project, err := canonicalOwnerContext(ctx, q, space, id)
	if err != nil {
		return "", err
	}
	return project, s.authorizeArea(ctx, auth, space, op, project)
}

func (s *Store) ListTaskTags(ctx context.Context, auth model.Auth, r model.TaskTagLookup) (model.TaskTagPage, error) {
	out := model.TaskTagPage{Tags: []model.TaskTag{}}
	if r.SpaceID == "" || r.ContextID == "" {
		return out, model.InvalidField("space_id and context_id are required to list project tags")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	project, err := s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryHistory)
	if err != nil {
		return out, err
	}
	out.Tags, err = s.readTaskTags(ctx, tx, auth, r.SpaceID, project, nil, "")
	return out, err
}

func (s *Store) readTaskTags(ctx context.Context, q querier, auth model.Auth, space, project string, ids []string, name string) ([]model.TaskTag, error) {
	query := "SELECT id,context_id,name,description FROM task_tags WHERE space_id=? AND merged_into IS NULL"
	args := []any{space}
	if project != "" {
		query += " AND context_id=?"
		args = append(args, project)
	}
	if name != "" {
		query += " AND normalized=?"
		args = append(args, model.NormalizeContextName(name))
	}
	if ids != nil {
		raw, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		query += " AND id IN (SELECT value FROM json_each(?))"
		args = append(args, string(raw))
	}
	rows, err := q.QueryContext(ctx, query+" ORDER BY normalized,id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []model.TaskTag{}
	for rows.Next() {
		var tag model.TaskTag
		if err = rows.Scan(&tag.ID, &tag.ContextID, &tag.Name, &tag.Description); err != nil {
			return nil, err
		}
		if err := s.authorizeArea(ctx, auth, space, policy.MemoryHistory, tag.ContextID); err != nil {
			if errors.Is(err, model.ErrDenied) {
				continue
			}
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func (s *ReadStore) ListTaskTags(ctx context.Context, auth model.Auth, r model.TaskTagLookup) (model.TaskTagPage, error) {
	return s.st.ListTaskTags(ctx, auth, r)
}

func currentTaskTagIDs(ctx context.Context, q querier, id string) ([]string, error) {
	var ids []string
	err := graphRows(ctx, q, "SELECT local_id FROM current_task_tags WHERE item_id=? ORDER BY local_id", []any{id}, func(row *sql.Rows) error {
		var tag string
		if err := row.Scan(&tag); err != nil {
			return err
		}
		ids = append(ids, tag)
		return nil
	})
	return ids, err
}

// Resolve retained IDs appearing in old requests or task revisions after an area merge.
func canonicalTaskTag(ctx context.Context, q querier, space, id string) (string, error) {
	var actual string
	err := q.QueryRowContext(ctx, "SELECT coalesce(merged_into,id) FROM task_tags WHERE space_id=? AND id=?", space, id).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return actual, err
}

func auditLocalTagRename(ctx context.Context, q querier, local, actor, op string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO tag_changes(tag_id,kind,item_id,binding_area,op,actor)
 SELECT tag_id,kind,item_id,binding_area,?,? FROM space_tag_members WHERE local_id=?`, op, actor, local)
	return err
}

func (c *wctx) mergeAreaTags(ctx context.Context, from, to string, legacy bool) error {
	var pairs [][2]string
	err := graphRows(ctx, c.tx, `SELECT a.id,b.id FROM task_tags a JOIN task_tags b ON a.space_id=b.space_id AND a.normalized=b.normalized
 WHERE a.space_id=? AND a.context_id=? AND b.context_id=? AND a.merged_into IS NULL AND b.merged_into IS NULL`, []any{c.space, from, to}, func(r *sql.Rows) error {
		var p [2]string
		if err := r.Scan(&p[0], &p[1]); err != nil {
			return err
		}
		pairs = append(pairs, p)
		return nil
	})
	if err != nil {
		return err
	}
	if legacy && len(pairs) > 0 {
		return model.ErrTaskTagNameConflict
	}
	for _, p := range pairs {
		losing, winning := p[0], p[1]
		for _, stmt := range []string{
			"INSERT OR IGNORE INTO current_task_tags SELECT item_id,? FROM current_task_tags WHERE local_id=?",
			"INSERT OR IGNORE INTO conversation_tags SELECT space_id,conversation_id,? FROM conversation_tags WHERE tag_id=?",
			"UPDATE task_tags SET merged_into=?1 WHERE merged_into=?2 OR id=?2",
		} {
			if _, err := c.tx.ExecContext(ctx, stmt, winning, losing); err != nil {
				return err
			}
		}
		if _, err = c.tx.ExecContext(ctx, "DELETE FROM current_task_tags WHERE local_id=?", losing); err != nil {
			return err
		}
		if _, err = c.tx.ExecContext(ctx, "DELETE FROM conversation_tags WHERE tag_id=?", losing); err != nil {
			return err
		}
	}
	if _, err = c.tx.ExecContext(ctx, "UPDATE task_tags SET context_id=? WHERE space_id=? AND context_id=? AND merged_into IS NULL", to, c.space, from); err != nil {
		return err
	}
	if _, err = c.tx.ExecContext(ctx, "INSERT OR IGNORE INTO object_tags SELECT tag_id,kind,? FROM object_tags WHERE kind='area' AND item_id=?", to, from); err != nil {
		return err
	}
	_, err = c.tx.ExecContext(ctx, "DELETE FROM object_tags WHERE kind='area' AND item_id=?", from)
	return err
}
