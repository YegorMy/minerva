package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func canonicalOwnerContext(ctx context.Context, q querier, space, id string) (string, error) {
	var canonical string
	err := q.QueryRowContext(ctx, "SELECT coalesce(merged_into,id) FROM owner_contexts WHERE space_id=? AND id=?", space, id).Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrNotFound
	}
	return canonical, err
}

func ownerContextInfo(ctx context.Context, q querier, space, id string) (model.OwnerContext, error) {
	x := model.OwnerContext{ID: id, Kind: "owner"}
	err := q.QueryRowContext(ctx, "SELECT name,description FROM owner_contexts WHERE space_id=? AND id=? AND merged_into IS NULL", space, id).Scan(&x.Name, &x.Description)
	if err != nil {
		return x, err
	}
	rows, err := q.QueryContext(ctx, "SELECT label FROM owner_context_names WHERE space_id=? AND context_id=? AND normalized<>? ORDER BY normalized", space, id, model.NormalizeContextName(x.Name))
	if err != nil {
		return x, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return x, err
		}
		x.Aliases = append(x.Aliases, s)
	}
	return x, rows.Err()
}

func (s *Store) WriteOwnerContext(ctx context.Context, auth model.Auth, r model.ContextWrite) (model.OwnerContext, error) {
	var zero model.OwnerContext
	if err := r.Validate(); err != nil {
		return zero, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, r.ID); err != nil {
		return zero, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return zero, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	id := r.ID
	name := strings.TrimSpace(r.Name)
	key := model.NormalizeContextName(name)
	var named string
	if name != "" {
		err = tx.QueryRowContext(ctx, "SELECT context_id FROM owner_context_names WHERE space_id=? AND normalized=?", r.SpaceID, key).Scan(&named)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return zero, err
		}
	}
	if id != "" {
		id, err = canonicalOwnerContext(ctx, tx, r.SpaceID, id)
		if err != nil {
			return zero, err
		}
		if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, id); err != nil {
			return zero, err
		}
	}
	switch r.Action {
	case "create":
		id = named
		if id == "" {
			id = app.NewID("ownerctx")
			if _, err = tx.ExecContext(ctx, "INSERT INTO owner_contexts(id,space_id,name,description) VALUES(?,?,?,?)", id, r.SpaceID, name, r.Description); err != nil {
				return zero, err
			}
		}
	case "rename", "alias":
		if named != "" && named != id {
			return zero, model.ErrConflict
		}
		if r.Action == "rename" {
			var old string
			if err = tx.QueryRowContext(ctx, "SELECT name FROM owner_contexts WHERE id=?", id).Scan(&old); err != nil {
				return zero, err
			}
			if old != name {
				change, _ := json.Marshal([]string{id, old, name})
				if err = audit(ctx, tx, auth.Principal, "context.rename", string(change)); err != nil {
					return zero, err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE owner_contexts SET name=? WHERE id=?", name, id); err != nil {
				return zero, err
			}
		}
	case "merge":
		target, err := canonicalOwnerContext(ctx, tx, r.SpaceID, r.TargetID)
		if err != nil {
			return zero, err
		}
		if err = s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, target); err != nil {
			return zero, err
		}
		if target != id {
			var clash bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_tags a JOIN task_tags b
				ON b.space_id=a.space_id AND b.normalized=a.normalized
				WHERE a.space_id=? AND a.context_id=? AND b.context_id=?)`, r.SpaceID, id, target).Scan(&clash)
			if err != nil {
				return zero, err
			}
			if clash {
				return zero, model.ErrTaskTagNameConflict
			}
			if _, err = tx.ExecContext(ctx, "UPDATE task_tags SET context_id=? WHERE space_id=? AND context_id=?", target, r.SpaceID, id); err != nil {
				return zero, err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE project_notes SET context_id=? WHERE space_id=? AND context_id=?", target, r.SpaceID, id); err != nil {
				return zero, err
			}
			if err = audit(ctx, tx, auth.Principal, "context.merge", id+"->"+target); err != nil {
				return zero, err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE owner_context_names SET context_id=? WHERE space_id=? AND context_id=?", target, r.SpaceID, id); err != nil {
				return zero, err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE owner_contexts SET merged_into=? WHERE space_id=? AND (id=? OR merged_into=?)", target, r.SpaceID, id, id); err != nil {
				return zero, err
			}
		}
		id = target
	}
	if name != "" && named == "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO owner_context_names(space_id,normalized,label,context_id) VALUES(?,?,?,?)", r.SpaceID, key, name, id); err != nil {
			return zero, err
		}
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, id); err != nil {
		return zero, err
	}
	out, err := ownerContextInfo(ctx, tx, r.SpaceID, id)
	if err != nil {
		return zero, err
	}
	return out, tx.Commit()
}

func (s *Store) FindOwnerContexts(ctx context.Context, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return model.ContextMatches{}, err
	}
	defer tx.Rollback()
	return s.findContexts(ctx, tx, auth, r)
}

func (s *Store) findContexts(ctx context.Context, tx *sql.Tx, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	out := model.ContextMatches{Candidates: []model.OwnerContext{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, r.ID); err != nil {
		return out, err
	}
	var err error
	id := r.ID
	key := model.NormalizeContextName(r.Name)
	if id != "" {
		id, err = canonicalOwnerContext(ctx, tx, r.SpaceID, id)
	} else if key != "" {
		err = tx.QueryRowContext(ctx, "SELECT context_id FROM owner_context_names WHERE space_id=? AND normalized=?", r.SpaceID, key).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
	}
	if err != nil {
		return out, err
	}
	if id != "" {
		if err = s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, id); err != nil {
			return out, err
		}
		x, err := ownerContextInfo(ctx, tx, r.SpaceID, id)
		out.Exact = &x
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 12
	}
	// Use literal substrings so punctuation in a name is searchable.
	where := ""
	args := []any{r.SpaceID}
	if key != "" {
		var parts []string
		words := strings.Fields(key)
		var significant []string
		for _, word := range words {
			if utf8.RuneCountInString(word) >= 3 {
				significant = append(significant, word)
			}
		}
		if len(significant) == 0 {
			significant = []string{key}
		}
		for _, word := range significant {
			parts = append(parts, "instr(n.normalized,?)>0 OR instr(?,n.normalized)>0")
			args = append(args, word, word)
		}
		where = " AND (" + strings.Join(parts, " OR ") + ")"
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.id,c.name FROM owner_context_names n JOIN owner_contexts c ON c.id=n.context_id WHERE n.space_id=?`+where+" ORDER BY c.name,c.id", args...)
	if err != nil {
		return out, err
	}
	var ids []string
	for rows.Next() {
		var candidate, name string
		if err = rows.Scan(&candidate, &name); err != nil {
			break
		}
		if s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, candidate) == nil {
			ids = append(ids, candidate)
			if len(ids) == r.Limit {
				break
			}
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return out, err
	}
	for _, candidate := range ids {
		x, e := ownerContextInfo(ctx, tx, r.SpaceID, candidate)
		if e != nil {
			return out, e
		}
		out.Candidates = append(out.Candidates, x)
	}
	return out, nil
}

func (s *ReadStore) FindOwnerContexts(ctx context.Context, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	return s.st.FindOwnerContexts(ctx, auth, r)
}
