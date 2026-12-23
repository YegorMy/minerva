package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type noteHead struct {
	ref         model.MemoryRef
	project     string
	projectName string
}

const urgencySQL = "coalesce(br.body->>'$.note.urgent',0)"

// Load only head coordinates before checking visibility on the same read transaction.
func activeNoteHeads(ctx context.Context, tx querier, space, where string, args ...any) ([]noteHead, error) {
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.current_revision,project.id,project.name
		FROM context_notes n JOIN owner_contexts c ON c.id=n.context_id
		JOIN owner_contexts project ON project.id=coalesce(c.merged_into,c.id)
		JOIN beliefs b ON b.id=n.belief_id
		JOIN belief_revisions br ON br.belief_id=b.id AND br.revision=b.current_revision
		WHERE n.space_id=? AND b.quarantined=0 AND br.status='active'`+where+
		" ORDER BY "+urgencySQL+" DESC,br.recorded_at DESC,b.id", append([]any{space}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var heads []noteHead
	for rows.Next() {
		h := noteHead{ref: model.MemoryRef{Kind: model.RefBelief}}
		if err = rows.Scan(&h.ref.ID, &h.ref.Revision, &h.project, &h.projectName); err != nil {
			return nil, err
		}
		heads = append(heads, h)
	}
	return heads, rows.Err()
}

func (s *Store) visibleNoteHead(ctx context.Context, q querier, auth model.Auth, space string, h noteHead) (bool, error) {
	if err := s.authorizeArea(ctx, auth, space, policy.MemoryHistory, h.project); err != nil {
		if errors.Is(err, model.ErrDenied) {
			return false, nil
		}
		return false, err
	}
	a, err := s.assess(ctx, q, auth, h.ref, space)
	if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if a.fresh != model.FreshnessCurrent {
		return false, nil
	}
	return true, nil
}

func (s *Store) visibleNote(ctx context.Context, tx querier, auth model.Auth, space string, h noteHead) (*model.Belief, error) {
	show, err := s.visibleNoteHead(ctx, tx, auth, space, h)
	if err != nil || !show {
		return nil, err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, "SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", h.ref.ID, h.ref.Revision).Scan(&raw); err != nil {
		return nil, err
	}
	var b model.Belief
	if err = json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	if b.Note == nil || (len(b.Evidence) == 0 && !model.TaskKind(b.RecordKind)) || (len(b.Evidence) > 0 && b.Evidence[0].Span == nil) {
		return nil, nil
	}
	return &b, nil
}

func (s *Store) notePointer(ctx context.Context, tx *sql.Tx, auth model.Auth, space string, h noteHead, b *model.Belief) (model.ContextNotePointer, error) {
	n := model.ContextNotePointer{Ref: h.ref, Kind: b.RecordKind, Statement: b.Statement, Assignee: b.Note.Assignee, Due: b.Note.Due, Urgent: b.Note.Urgent, SelfAssigned: b.Note.SelfAssigned}
	if len(b.Evidence) > 0 {
		n.Source = *b.Evidence[0].Span
	}
	if model.TaskKind(b.RecordKind) {
		ids, err := currentTaskTagIDs(ctx, tx, h.ref.ID)
		if err != nil {
			return n, err
		}
		if len(ids) > 0 {
			n.Tags, err = s.readTaskTags(ctx, tx, auth, space, "", ids, "")
			if err != nil {
				return n, err
			}
		}
		n.TaskStatus, n.TransitionCount, err = taskHistorySummary(ctx, tx, h.ref.ID)
		if err != nil {
			return n, err
		}
		n.Related, err = s.relatedTasks(ctx, tx, auth, space, h.ref.ID)
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (s *Store) ListTasks(ctx context.Context, auth model.Auth, r model.TaskListRequest) (model.TaskList, error) {
	out := model.TaskList{Tasks: []model.ListedTask{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 50
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	auth, err = s.openAreas(ctx, tx, auth, r.SpaceID)
	if err != nil {
		return out, err
	}
	where := " AND br.record_kind IN ('commitment','plan')"
	var args []any
	if r.ContextID != "" {
		id, err := s.authorizedOwnerContext(ctx, tx, auth, r.SpaceID, r.ContextID, policy.MemoryHistory)
		if err != nil {
			return out, err
		}
		where += " AND project.id=?"
		args = append(args, id)
	}
	if r.Urgent != nil {
		where += " AND " + urgencySQL + "=?"
		args = append(args, *r.Urgent)
	}
	if r.SelfAssigned {
		where += " AND br.body->>'$.note.self_assigned'=1"
	}
	if r.Assignee != "" {
		where += " AND br.body->>'$.note.assignee'=?"
		args = append(args, r.Assignee)
	}
	if r.TagName != "" {
		tags, err := s.readTaskTags(ctx, tx, auth, r.SpaceID, "", nil, r.TagName)
		if err != nil || len(tags) == 0 {
			return out, err
		}
		ids := make([]string, 0, len(tags))
		for _, tag := range tags {
			ids = append(ids, tag.ID)
		}
		raw, err := json.Marshal(ids)
		if err != nil {
			return out, err
		}
		where += " AND EXISTS(SELECT 1 FROM current_task_tags mt WHERE mt.item_id=b.id AND mt.local_id IN (SELECT value FROM json_each(?)))"
		args = append(args, string(raw))
	}
	heads, err := activeNoteHeads(ctx, tx, r.SpaceID, where, args...)
	if err != nil {
		return out, err
	}
	for _, h := range heads {
		note, err := s.visibleNote(ctx, tx, auth, r.SpaceID, h)
		if err != nil {
			return out, err
		}
		if note == nil {
			continue
		}
		out.Total++
		if len(out.Tasks) == r.Limit {
			out.Truncated = true
			continue
		}
		pointer, err := s.notePointer(ctx, tx, auth, r.SpaceID, h, note)
		if err != nil {
			return out, err
		}
		out.Tasks = append(out.Tasks, model.ListedTask{ContextNotePointer: pointer, ContextID: h.project, ContextName: h.projectName})
	}
	return out, nil
}

func (s *ReadStore) ListTasks(ctx context.Context, auth model.Auth, r model.TaskListRequest) (model.TaskList, error) {
	return s.st.ListTasks(ctx, auth, r)
}
