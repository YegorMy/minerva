package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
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
		err = tx.QueryRowContext(ctx, `UPDATE task_tags SET name=?,normalized=?,description=coalesce(?,description)
			WHERE id=? AND space_id=? AND context_id=? RETURNING id,context_id,name,description`, name, key, r.Description, r.ID, r.SpaceID, project).Scan(&tag.ID, &tag.ContextID, &tag.Name, &tag.Description)
		if errors.Is(err, sql.ErrNoRows) {
			return model.TaskTag{}, model.ErrNotFound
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
	if err := s.authorize(ctx, auth, space, op, id); err != nil {
		return "", err
	}
	project, err := canonicalOwnerContext(ctx, q, space, id)
	if err != nil {
		return "", err
	}
	return project, s.authorize(ctx, auth, space, op, project)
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
	query := "SELECT id,context_id,name,description FROM task_tags WHERE space_id=?"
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
		if err := s.authorize(ctx, auth, space, policy.MemoryHistory, tag.ContextID); err != nil {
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
