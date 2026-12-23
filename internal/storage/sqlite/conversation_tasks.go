package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type conversationTaskStep struct {
	head       noteHead
	number     int64
	recordedAt string
	decision   bool
	source     bool
	event      string
}

func conversationTaskSteps(ctx context.Context, q querier, r model.ConversationTaskHistoryRequest) ([]conversationTaskStep, error) {
	decision, source := r.ConversationID, r.ConversationID
	switch r.Relation {
	case model.TaskDecidedHere:
		source = ""
	case model.TaskBasedOn:
		decision = ""
	}
	// Keep the two routes in a single query so a step matching both has one row.
	rows, err := q.QueryContext(ctx, `SELECT t.task_id,b.current_revision,coalesce(o.merged_into,o.id),t.number,t.recorded_at,
		(t.decision_conversation_id=? AND t.decision_conversation_id<>''),
		(t.source_conversation_id=? AND t.source_state='verified'),
		t.source_event_id
		FROM task_transitions t JOIN beliefs b ON b.id=t.task_id
		JOIN context_notes n ON n.belief_id=b.id JOIN owner_contexts o ON o.id=n.context_id
		WHERE b.space_id=? AND b.quarantined=0 AND (
			(t.decision_conversation_id=? AND t.decision_conversation_id<>'') OR
			(t.source_conversation_id=? AND t.source_conversation_id<>'' AND t.source_state='verified'))
		AND (?=0 OR (t.baseline=0 AND t.task_status='created'))
		ORDER BY t.recorded_at DESC,t.task_id,t.number DESC`, decision, source, r.SpaceID, decision, source, r.CreatedOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []conversationTaskStep
	for rows.Next() {
		c := conversationTaskStep{head: noteHead{ref: model.MemoryRef{Kind: model.RefBelief}}}
		if err := rows.Scan(&c.head.ref.ID, &c.head.ref.Revision, &c.head.project, &c.number, &c.recordedAt, &c.decision, &c.source, &c.event); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func (c conversationTaskStep) isAfterCursor(r *model.TaskTransitionCursor) bool {
	if r == nil {
		return true
	}
	if record := r.RecordedAt.UTC().Format(taskRecordedAtLayout); c.recordedAt != record {
		return c.recordedAt < record
	}
	if c.head.ref.ID != r.TaskID {
		return c.head.ref.ID > r.TaskID
	}
	return c.number < r.Number
}

func (s *Store) ConversationTaskHistory(ctx context.Context, auth model.Auth, r model.ConversationTaskHistoryRequest) (model.ConversationTaskHistoryPage, error) {
	out := model.ConversationTaskHistoryPage{Transitions: []model.ConversationTaskTransition{}}
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, r.ConversationID); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	if r.Limit == 0 {
		r.Limit = 30
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.readTx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()

	conversation, err := loadConvRow(ctx, tx, r.ConversationID)
	// A known decision address can be queried before its conversation imports.
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return out, err
	}
	if err == nil {
		if conversation.Space != r.SpaceID {
			return out, missingFor(auth)
		}
		if conversation.Deleted {
			return out, model.ErrDeleted
		}
	}
	rows, err := conversationTaskSteps(ctx, tx, r)
	if err != nil {
		return out, err
	}
	seen := make(map[string]bool)
	for _, row := range rows {
		task := row.head.ref.ID
		visible, known := seen[task]
		if !known {
			visible, err = s.visibleNoteHead(ctx, tx, auth, r.SpaceID, row.head)
			if err != nil {
				return out, err
			}
			seen[task] = visible
		}
		if !visible {
			continue
		}
		var relations []string
		if row.decision {
			relations = append(relations, model.TaskDecidedHere)
		}
		if row.source && row.event != "" {
			err := s.authorize(ctx, auth, r.SpaceID, policy.SourceRead, row.event)
			if err != nil && !errors.Is(err, model.ErrDenied) {
				return out, err
			}
			if err == nil {
				info, err := eventStateQ(ctx, tx, row.event)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return out, err
				}
				if err == nil && info.space == r.SpaceID && !info.deleted {
					relations = append(relations, model.TaskBasedOn)
				}
			}
		}
		if len(relations) == 0 {
			continue
		}
		out.Total++
		if out.NextBefore != nil || !row.isAfterCursor(r.Before) {
			continue
		}
		if len(out.Transitions) == r.Limit {
			last := out.Transitions[r.Limit-1]
			out.NextBefore = &model.TaskTransitionCursor{RecordedAt: last.RecordedAt, TaskID: last.Ref.ID, Number: last.Number}
			continue
		}
		step, err := scanTaskTransition(tx.QueryRowContext(ctx, "SELECT "+taskTransitionColumns+" FROM task_transitions WHERE task_id=? AND number=?", task, row.number))
		if err != nil {
			return out, err
		}
		if err := s.redactTaskTransition(ctx, tx, auth, r.SpaceID, &step); err != nil {
			return model.ConversationTaskHistoryPage{}, err
		}
		out.Transitions = append(out.Transitions, model.ConversationTaskTransition{TaskTransition: step, Relations: relations})
	}
	return out, nil
}

func (s *ReadStore) ConversationTaskHistory(ctx context.Context, auth model.Auth, r model.ConversationTaskHistoryRequest) (model.ConversationTaskHistoryPage, error) {
	return s.st.ConversationTaskHistory(ctx, auth, r)
}
