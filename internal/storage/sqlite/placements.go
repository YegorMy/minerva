package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func (c *wctx) placementBasis(ctx context.Context, in *model.TaskSourceChoice) (model.TaskSourceChoice, error) {
	source := model.TaskSourceChoice{Kind: "self"}
	if in == nil {
		return source, nil
	}
	if err := model.ValidatePlacementSource(in); err != nil {
		return source, err
	}
	source = *in
	if source.Kind == model.TaskSourceRef {
		verified, _, _, err := c.prepareTaskSource(ctx, &model.TaskTransitionWrite{Source: source}, c.auth.Principal)
		if err != nil {
			return source, err
		}
		if verified.Role != "owner" && verified.Role != "person" {
			return source, model.InvalidField("source.ref must identify an owner message")
		}
		source.Quote = ""
	}
	return source, nil
}

// Use the same event and conversation visibility rules on replay and display as on creation.
func (c *wctx) checkPlacementRef(ctx context.Context, ref *model.SourceRef) error {
	if ref == nil {
		return nil
	}
	_, _, _, err := c.prepareTaskSource(ctx, &model.TaskTransitionWrite{Source: model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: ref}}, c.auth.Principal)
	return err
}

func (c *wctx) recordPlacement(ctx context.Context, kind, id, action, from, to string, version int64, basis model.TaskSourceChoice) error {
	raw, err := json.Marshal(basis)
	if err != nil {
		return err
	}
	_, err = c.tx.ExecContext(ctx, `INSERT INTO item_placements(space_id,kind,item_id,version,action,from_area_id,to_area_id,actor,basis)
 VALUES(?,?,?,?,?,nullif(?,''),?,?,?)`, c.space, kind, id, version, action, from, to, c.auth.Principal, string(raw))
	return err
}

func (c *wctx) firstPlacement(ctx context.Context, kind, id, home string, source *model.TaskSourceChoice) error {
	basis, err := c.placementBasis(ctx, source)
	if err != nil {
		return err
	}
	return c.recordPlacement(ctx, kind, id, "created", "", home, 1, basis)
}

func placedBeliefKind(record string) string {
	if model.TaskKind(record) {
		return "task"
	}
	return "note"
}

// The home comes from the current membership, including redirects. Audit coordinates
// remain historical; disclose an old home or a source only while it is visible.
func (s *Store) itemPlacement(ctx context.Context, q querier, auth model.Auth, space, kind, id, home string) (model.AreaPlacement, error) {
	p := model.AreaPlacement{AreaID: home}
	var from, actor, raw string
	err := q.QueryRowContext(ctx, `SELECT version,action,coalesce(from_area_id,''),actor,basis FROM item_placements
 WHERE space_id=? AND kind=? AND item_id=? ORDER BY version DESC LIMIT 1`, space, kind, id).Scan(&p.Version, &p.Action, &from, &actor, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Actor = &actor
	if from != "" {
		_, err := s.authorizedOwnerContext(ctx, q, auth, space, from, policy.MemoryHistory)
		if err == nil {
			p.FromAreaID = from
		} else if !errors.Is(err, model.ErrDenied) {
			return p, err
		}
	}
	var basis model.TaskSourceChoice
	if err := json.Unmarshal([]byte(raw), &basis); err != nil {
		return p, err
	}
	if basis.Ref != nil {
		c := wctx{s: s, tx: q, auth: auth, space: space}
		err := c.checkPlacementRef(ctx, basis.Ref)
		if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrDeleted) {
			return p, nil
		}
		if err != nil {
			return p, err
		}
	}
	p.Basis = &basis
	return p, nil
}

func (c *wctx) visibleItem(ctx context.Context, kind, id string) (tagObject, error) {
	var o tagObject
	var home string
	if kind == "project_note" {
		err := c.tx.QueryRowContext(ctx, "SELECT n.context_id,v.title"+projectHeads+" WHERE n.space_id=? AND n.id=? AND (v.state='published' OR (v.state='draft' AND n.author=?))", c.space, id, c.auth.Principal).Scan(&home, &o.Title)
		if errors.Is(err, sql.ErrNoRows) {
			return tagObject{}, model.ErrNotFound
		}
		if err != nil {
			return tagObject{}, err
		}
	} else {
		h := noteHead{ref: model.MemoryRef{ID: id, Kind: model.RefBelief}}
		err := c.tx.QueryRowContext(ctx, `SELECT b.current_revision,coalesce(o.merged_into,o.id,'') FROM beliefs b
   LEFT JOIN context_notes n ON n.belief_id=b.id LEFT JOIN owner_contexts o ON o.id=n.context_id
   WHERE b.space_id=? AND b.id=? AND b.quarantined=0`, c.space, id).Scan(&h.ref.Revision, &home)
		if errors.Is(err, sql.ErrNoRows) {
			return tagObject{}, model.ErrNotFound
		}
		if err != nil {
			return tagObject{}, err
		}
		h.project = home
		b, err := c.s.visibleNote(ctx, c.tx, c.auth, c.space, h)
		if err != nil {
			return tagObject{}, err
		}
		if b == nil || placedBeliefKind(b.RecordKind) != kind {
			return tagObject{}, model.ErrNotFound
		}
		o.Title = areaLine(b.Statement, 160)
		if b.Note.SelfAssigned {
			o.selfAssignee = b.Note.Assignee
		}
	}
	for _, object := range []string{id, home} {
		if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryHistory, object); err != nil {
			if errors.Is(err, model.ErrDenied) {
				return tagObject{}, model.ErrNotFound
			}
			return tagObject{}, err
		}
	}
	o.Home = home
	return o, nil
}

type tagObject struct{ Home, Title, selfAssignee string }

func (c *wctx) mayWriteItem(ctx context.Context, id string, o tagObject) error {
	if o.selfAssignee != "" && o.selfAssignee != c.auth.Principal {
		return model.ErrDenied
	}
	for _, obj := range []string{id, o.Home} {
		if err := c.s.authorize(ctx, c.auth, c.space, policy.MemoryWrite, obj); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) MoveAreaItem(ctx context.Context, auth model.Auth, r model.AreaMove) (model.AreaMoveReceipt, error) {
	var out model.AreaMoveReceipt
	if err := r.Validate(); err != nil {
		return out, err
	}
	args := r
	args.SessionID = ""
	digest, err := schemeDigest("area.move.v1", args)
	if err != nil {
		return out, err
	}
	err = s.txn(ctx, "area.move", func(q querier) error {
		c := wctx{s: s, tx: q, auth: auth, space: r.SpaceID}
		obj, err := c.visibleItem(ctx, r.Kind, r.ID)
		if err != nil {
			return err
		}
		var prior, raw string
		err = q.QueryRowContext(ctx, "SELECT digest,response FROM item_move_receipts WHERE space_id=? AND actor=? AND request_id=?", r.SpaceID, auth.Principal, r.RequestID).Scan(&prior, &raw)
		if err == nil {
			if prior != digest {
				return model.ErrRequestReused
			}
			if err = json.Unmarshal([]byte(raw), &out); err != nil {
				return err
			}
			for _, previous := range []string{out.FromAreaID, out.ToAreaID} {
				if previous == "" {
					continue
				}
				if _, err = s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, previous, policy.MemoryHistory); err != nil {
					return err
				}
			}
			return c.checkPlacementRef(ctx, out.Basis.Ref)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		home := obj.Home
		if err := c.mayWriteItem(ctx, r.ID, obj); err != nil {
			return err
		}
		to, err := s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, r.ToAreaID, policy.MemoryWrite)
		if err != nil {
			return err
		}
		if _, err = s.authorizedOwnerContext(ctx, q, auth, r.SpaceID, r.ToAreaID, policy.MemoryHistory); err != nil {
			return err
		}
		var version int64
		if err = q.QueryRowContext(ctx, "SELECT coalesce(max(version),0) FROM item_placements WHERE space_id=? AND kind=? AND item_id=?", r.SpaceID, r.Kind, r.ID).Scan(&version); err != nil {
			return err
		}
		if version != *r.ExpectedPlacementVersion {
			return &model.PlacementConflict{AreaID: home, Version: version}
		}
		basis, err := c.placementBasis(ctx, r.Source)
		if err != nil {
			return err
		}
		if home != to {
			if r.Kind == "project_note" {
				_, err = q.ExecContext(ctx, "UPDATE project_notes SET context_id=? WHERE space_id=? AND id=?", to, r.SpaceID, r.ID)
			} else {
				_, err = q.ExecContext(ctx, `INSERT INTO context_notes(belief_id,space_id,context_id) VALUES(?,?,?) ON CONFLICT(belief_id) DO UPDATE SET context_id=excluded.context_id`, r.ID, r.SpaceID, to)
			}
			if err != nil {
				return err
			}
			version++
			if err = c.recordPlacement(ctx, r.Kind, r.ID, "moved", home, to, version, basis); err != nil {
				return err
			}
		}
		out = model.AreaMoveReceipt{RequestID: r.RequestID, Kind: r.Kind, ID: r.ID, FromAreaID: home, ToAreaID: to, Version: version, Actor: auth.Principal, Basis: basis}
		response, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, "INSERT INTO item_move_receipts VALUES(?,?,?,?,?)", r.SpaceID, auth.Principal, r.RequestID, digest, string(response))
		return err
	})
	if err != nil {
		return model.AreaMoveReceipt{}, err
	}
	return out, nil
}
