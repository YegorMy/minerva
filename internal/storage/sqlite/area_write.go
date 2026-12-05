package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func (s *Store) WriteOwnerContext(ctx context.Context, auth model.Auth, r model.ContextWrite) (model.OwnerContext, error) {
	var out model.OwnerContext
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, r.ID); err != nil {
		return out, err
	}
	r.Name = strings.TrimSpace(r.Name)
	r.ParentIDs = slices.Clone(r.ParentIDs)
	slices.Sort(r.ParentIDs)
	r.ParentIDs = slices.Compact(r.ParentIDs)
	argsForReplay := r
	argsForReplay.SessionID = ""
	digest, err := schemeDigest("area_change_v1", argsForReplay)
	if err != nil {
		return out, err
	}
	err = s.txn(ctx, "context.edit", func(q querier) error {
		c := wctx{s: s, tx: q, auth: auth, space: r.SpaceID}
		if r.RequestID != "" {
			var saved string
			var response []byte
			err := q.QueryRowContext(ctx, "SELECT digest,response FROM area_changes WHERE space_id=? AND author=? AND request_id=?", r.SpaceID, auth.Principal, r.RequestID).Scan(&saved, &response)
			if err == nil {
				if saved != digest {
					return model.ErrRequestReused
				}
				if err = json.Unmarshal(response, &out); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// Each input ID must remain writable on a retry as well as on the first call.
		resolve := func(id string) (string, error) {
			return s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, id, policy.MemoryWrite)
		}
		for _, id := range []*string{&r.ID, &r.ParentID, &r.TargetID} {
			if *id != "" {
				canonical, e := resolve(*id)
				if e != nil {
					return e
				}
				*id = canonical
			}
		}
		for i, p := range r.ParentIDs {
			parent, e := resolve(p)
			if e != nil {
				return e
			}
			r.ParentIDs[i] = parent
		}
		if out.Receipt != nil {
			for _, id := range append(slices.Clone(out.ParentIDs), out.ID) {
				if _, e := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, id, policy.MemoryHistory); e != nil {
					return e
				}
			}
			if r.Source.Ref != nil {
				return s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, r.Source.Ref.EventID)
			}
			return nil
		}
		source := model.TaskSourceChoice{Kind: "self"}
		if r.Source != nil {
			source = *r.Source
		}
		if source.Kind == model.TaskSourceRef {
			verified, _, _, e := c.prepareTaskSource(ctx, &model.TaskTransitionWrite{Source: source}, auth.Principal)
			if e != nil {
				return e
			}
			if verified.Role != "owner" && verified.Role != "person" {
				return model.InvalidField("source.ref must identify an owner message")
			}
			source.Quote = "" // the immutable revision/span is sufficient
		}
		id, changed, e := c.applyAreaEdit(ctx, r)
		if e != nil {
			return e
		}
		g, e := readAreaGraph(ctx, q, r.SpaceID)
		if e != nil {
			return e
		}
		v, e := s.viewAreas(ctx, g, auth, r.SpaceID)
		if e != nil {
			return e
		}
		if !v.visible[id] {
			return model.ErrDenied
		}
		if e = g.validate(ctx, id); e != nil {
			var clash *model.AreaNameConflict
			if errors.As(e, &clash) {
				if !v.visible[clash.Candidate.ID] {
					return model.ErrConflict
				}
				candidate := v.info(clash.Candidate.ID)
				return &model.AreaNameConflict{Candidate: &candidate}
			}
			return e
		}
		out = v.info(id)
		out.PrimaryParentID = ""
		out.Path = nil // paths are computed by context_find, not frozen in write receipts
		if !changed && r.RequestID == "" {
			return nil
		}
		r.Source = nil
		args, e := json.Marshal(r)
		if e != nil {
			return e
		}
		basis, e := json.Marshal(source)
		if e != nil {
			return e
		}
		res, e := q.ExecContext(ctx, `INSERT INTO area_changes(space_id,author,request_id,digest,action,area_id,arguments,source,response)
   VALUES(?,?,nullif(?,''),?,?,?,?,?,'{}')`, r.SpaceID, auth.Principal, r.RequestID, digest, r.Action, id, string(args), string(basis))
		if e != nil {
			return e
		}
		change, e := res.LastInsertId()
		if e != nil {
			return e
		}
		if r.RequestID != "" {
			out.Receipt = &model.AreaReceipt{RequestID: r.RequestID, Action: r.Action, AreaID: id, ChangeID: change}
			response, e := json.Marshal(out)
			if e != nil {
				return e
			}
			_, e = q.ExecContext(ctx, "UPDATE area_changes SET response=? WHERE id=?", string(response), change)
			return e
		}
		return nil
	})
	if err != nil {
		return model.OwnerContext{}, err
	}
	return out, nil
}

func (c *wctx) applyAreaEdit(ctx context.Context, r model.ContextWrite) (string, bool, error) {
	id := r.ID
	key := model.NormalizeContextName(r.Name)
	switch r.Action {
	case "create":
		if r.RequestID == "" {
			err := c.tx.QueryRowContext(ctx, `SELECT n.context_id FROM owner_context_names n WHERE n.space_id=? AND n.normalized=?
    AND NOT EXISTS(SELECT 1 FROM area_edges e WHERE e.space_id=n.space_id AND e.child_id=n.context_id)`, c.space, key).Scan(&id)
			if err == nil {
				// A hidden root reserves its name, but cannot be reused or disclosed.
				if e := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, id); errors.Is(e, model.ErrDenied) {
					return "", false, model.ErrConflict
				} else if e != nil {
					return "", false, e
				}
				return id, false, c.s.authorize(ctx, c.auth, c.space, policy.MemoryWrite, id)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", false, err
			}
		}
		id = app.NewID("ownerctx")
		if _, err := c.tx.ExecContext(ctx, "INSERT INTO owner_contexts(id,space_id,name,description) VALUES(?,?,?,?)", id, c.space, r.Name, r.Description); err != nil {
			return "", false, err
		}
		for _, p := range r.ParentIDs {
			if err := c.linkArea(ctx, p, id); err != nil {
				return "", false, err
			}
		}
	case "rename":
		var old string
		if err := c.tx.QueryRowContext(ctx, "SELECT name FROM owner_contexts WHERE id=?", id).Scan(&old); err != nil {
			return "", false, err
		}
		if old != r.Name {
			change, _ := json.Marshal([]string{id, old, r.Name})
			if err := audit(ctx, c.tx, c.auth.Principal, "context.rename", string(change)); err != nil {
				return "", false, err
			}
			if _, err := c.tx.ExecContext(ctx, "UPDATE owner_contexts SET name=? WHERE id=?", r.Name, id); err != nil {
				return "", false, err
			}
		}
	case "alias":
	case "link":
		return id, true, c.linkArea(ctx, r.ParentID, id)
	case "unlink":
		_, err := c.tx.ExecContext(ctx, "DELETE FROM area_edges WHERE space_id=? AND parent_id=? AND child_id=?", c.space, r.ParentID, id)
		return id, true, err
	case "merge":
		if id == r.TargetID {
			return id, false, nil
		}
		return r.TargetID, true, c.mergeAreas(ctx, id, r.TargetID)
	}
	_, err := c.tx.ExecContext(ctx, `INSERT INTO owner_context_names(space_id,normalized,label,context_id) VALUES(?,?,?,?)
 ON CONFLICT(space_id,context_id,normalized) DO NOTHING`, c.space, key, r.Name, id)
	return id, true, err
}

func (c *wctx) linkArea(ctx context.Context, parent, child string) error {
	if parent == child {
		return model.ErrAreaCycle
	}
	_, err := c.tx.ExecContext(ctx, "INSERT INTO area_edges(space_id,parent_id,child_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", c.space, parent, child)
	return err
}

func (c *wctx) mergeAreas(ctx context.Context, id, target string) error {
	var clash bool
	if err := c.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_tags a JOIN task_tags b
  ON b.space_id=a.space_id AND b.normalized=a.normalized WHERE a.space_id=? AND a.context_id=? AND b.context_id=?)`, c.space, id, target).Scan(&clash); err != nil {
		return err
	}
	if clash {
		return model.ErrTaskTagNameConflict
	}
	// Repoint every incident edge. Only the two endpoints become one node.
	err := graphRows(ctx, c.tx, `SELECT parent_id FROM area_edges WHERE space_id=? AND child_id=?
 UNION SELECT child_id FROM area_edges WHERE space_id=? AND parent_id=?`, []any{c.space, id, c.space, id}, func(rows *sql.Rows) error {
		var neighbor string
		if err := rows.Scan(&neighbor); err != nil {
			return err
		}
		for _, op := range []policy.Operation{policy.MemoryHistory, policy.MemoryWrite} {
			err := c.s.authorize(ctx, c.auth, c.space, op, neighbor)
			if errors.Is(err, model.ErrDenied) {
				return model.ErrConflict
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT OR IGNORE INTO area_edges SELECT space_id,parent_id,? FROM area_edges WHERE space_id=? AND child_id=? AND parent_id<>?`, []any{target, c.space, id, target}},
		{`INSERT OR IGNORE INTO area_edges SELECT space_id,?,child_id FROM area_edges WHERE space_id=? AND parent_id=? AND child_id<>?`, []any{target, c.space, id, target}},
		{"DELETE FROM area_edges WHERE space_id=? AND (parent_id=? OR child_id=?)", []any{c.space, id, id}},
		{"UPDATE task_tags SET context_id=? WHERE space_id=? AND context_id=?", []any{target, c.space, id}},
		{"UPDATE project_notes SET context_id=? WHERE space_id=? AND context_id=?", []any{target, c.space, id}},
		{`INSERT OR IGNORE INTO owner_context_names SELECT space_id,normalized,label,? FROM owner_context_names WHERE space_id=? AND context_id=?`, []any{target, c.space, id}},
		{"DELETE FROM owner_context_names WHERE space_id=? AND context_id=?", []any{c.space, id}},
		{"UPDATE owner_contexts SET merged_into=? WHERE space_id=? AND (id=? OR merged_into=?)", []any{target, c.space, id, id}},
	} {
		if _, err := c.tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return audit(ctx, c.tx, c.auth.Principal, "context.merge", id+"->"+target)
}
