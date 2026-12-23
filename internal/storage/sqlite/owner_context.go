package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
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

func (s *Store) FindOwnerContexts(ctx context.Context, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	var out model.ContextMatches
	err := s.readerSnapshot(ctx, func(q querier) error {
		auth, err := s.openAreas(ctx, q, auth, r.SpaceID)
		if err != nil {
			return err
		}
		out, err = s.findContexts(ctx, q, auth, r)
		return err
	})
	return out, err
}

func (s *Store) findContexts(ctx context.Context, tx querier, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	var zero model.ContextMatches
	if err := r.Validate(); err != nil {
		return zero, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, r.ID); err != nil {
		return zero, err
	}
	if r.ID != "" {
		id, err := canonicalOwnerContext(ctx, tx, r.SpaceID, r.ID)
		if err != nil {
			return zero, err
		}
		r.ID = id
	}
	g, err := readAreaGraph(ctx, tx, r.SpaceID)
	if err != nil {
		return zero, err
	}
	visible, err := s.viewAreas(ctx, g, auth, r.SpaceID)
	if err != nil {
		return zero, err
	}
	return visible.lookup(ctx, auth.Principal, r)
}

func (s *ReadStore) FindOwnerContexts(ctx context.Context, auth model.Auth, r model.ContextLookup) (model.ContextMatches, error) {
	return s.st.FindOwnerContexts(ctx, auth, r)
}
