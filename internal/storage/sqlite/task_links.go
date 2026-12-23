package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Project through the current home context so a context merge keeps links readable.
const taskPeerFrom = ` FROM beliefs b JOIN context_notes n ON n.belief_id=b.id
	JOIN owner_contexts c ON c.id=n.context_id JOIN owner_contexts project ON project.id=coalesce(c.merged_into,c.id)
	JOIN belief_revisions br ON br.belief_id=b.id AND br.revision=b.current_revision
	WHERE b.space_id=? AND b.quarantined=0 AND br.record_kind IN ('commitment','plan')
	AND br.status IN ('active','completed','archived')`

func (c *wctx) applyTaskLinks(ctx context.Context, id string, changes model.TaskLinkChanges) error {
	for _, peer := range changes.Add {
		if err := c.changeTaskLink(ctx, id, peer, true); err != nil {
			return err
		}
	}
	for _, peer := range changes.Remove {
		if err := c.changeTaskLink(ctx, id, peer, false); err != nil {
			return err
		}
	}
	return nil
}

func (c *wctx) changeTaskLink(ctx context.Context, id, peer string, add bool) error {
	h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief, ID: peer}}
	err := c.tx.QueryRowContext(ctx, "SELECT b.current_revision,project.id"+taskPeerFrom+" AND b.id=?", c.space, peer).Scan(&h.ref.Revision, &h.project)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrTaskLinkTarget
	}
	if err != nil {
		return err
	}
	show, err := c.s.visibleNoteHead(ctx, c.tx, c.auth, c.space, h)
	if err != nil {
		return err
	}
	if !show {
		return model.ErrTaskLinkTarget
	}
	for _, object := range []string{peer, h.project} {
		if err = c.s.authorize(ctx, c.auth, c.space, policy.MemoryWrite, object); err != nil {
			return err
		}
	}
	left, right := min(id, peer), max(id, peer)
	if add {
		_, err = c.tx.ExecContext(ctx, `INSERT INTO task_links(space_id,left_id,right_id) VALUES(?,?,?)
			ON CONFLICT(space_id,left_id,right_id) DO NOTHING`, c.space, left, right)
	} else {
		_, err = c.tx.ExecContext(ctx, "DELETE FROM task_links WHERE space_id=? AND left_id=? AND right_id=?", c.space, left, right)
	}
	return err
}

func (s *Store) relatedTasks(ctx context.Context, q querier, auth model.Auth, space, id string) ([]model.RelatedTask, error) {
	rows, err := q.QueryContext(ctx, `SELECT b.id,b.current_revision,project.id,project.name,br.status,
		substr(br.body->>'$.statement',1,160)`+taskPeerFrom+` AND b.id IN (
		SELECT right_id FROM task_links WHERE space_id=? AND left_id=?
		UNION ALL SELECT left_id FROM task_links WHERE space_id=? AND right_id=?)
		ORDER BY b.id`, space, space, id, space, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type peer struct {
		note     model.RelatedTask
		revision int64
	}
	var peers []peer
	for rows.Next() {
		var v peer
		var status string
		n := &v.note
		if err = rows.Scan(&n.ID, &v.revision, &n.ContextID, &n.ContextName, &status, &n.Statement); err != nil {
			return nil, err
		}
		n.Closed = status != model.StatusActive
		peers = append(peers, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	var out []model.RelatedTask
	for _, v := range peers {
		n := v.note
		h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief, ID: n.ID, Revision: v.revision}, project: n.ContextID}
		show, err := s.visibleNoteHead(ctx, q, auth, space, h)
		if err != nil {
			return nil, err
		}
		if show {
			out = append(out, n)
		}
	}
	return out, nil
}
