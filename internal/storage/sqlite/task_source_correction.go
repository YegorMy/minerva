package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const taskSourceCorrectionDigest = "task_source_correction_v1"

func (s *Store) CorrectTaskTransitionSource(ctx context.Context, auth model.Auth, r model.TaskSourceCorrectionRequest) (model.TaskTransition, error) {
	if err := r.Validate(); err != nil {
		return model.TaskTransition{}, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, r.TaskID); err != nil {
		return model.TaskTransition{}, err
	}
	digest, err := schemeDigest(taskSourceCorrectionDigest, r)
	if err != nil {
		return model.TaskTransition{}, err
	}
	var out model.TaskTransition
	err = s.txn(ctx, "task.source.correct", func(q querier) error {
		var err error
		out, err = s.correctTaskSourceTx(ctx, q, auth, r, digest)
		return err
	})
	if err != nil {
		return model.TaskTransition{}, err
	}
	return out, nil
}

func (s *Store) correctTaskSourceTx(ctx context.Context, q querier, auth model.Auth, r model.TaskSourceCorrectionRequest, digest string) (model.TaskTransition, error) {
	var zero model.TaskTransition
	h, err := taskNoteHead(ctx, q, auth, r.SpaceID, r.TaskID)
	if err != nil {
		return zero, err
	}
	if err := s.authorize(ctx, auth, r.SpaceID, policy.MemoryWrite, h.project); err != nil {
		return zero, err
	}
	visible, err := s.visibleNoteHead(ctx, q, auth, r.SpaceID, h)
	if err != nil {
		return zero, err
	}
	if !visible {
		return zero, missingFor(auth)
	}
	var selfAssignee string
	if err := q.QueryRowContext(ctx, `SELECT CASE WHEN body->>'$.note.self_assigned'=1
		THEN coalesce(body->>'$.note.assignee','') ELSE '' END FROM belief_revisions
		WHERE belief_id=? AND revision=?`, h.ref.ID, h.ref.Revision).Scan(&selfAssignee); err != nil {
		return zero, err
	}
	if selfAssignee != "" && selfAssignee != auth.Principal {
		return zero, model.ErrDenied
	}

	step, err := scanTaskTransition(q.QueryRowContext(ctx, "SELECT "+taskTransitionColumns+" FROM task_transitions WHERE task_id=? AND number=?", r.TaskID, r.Number))
	if errors.Is(err, sql.ErrNoRows) {
		return zero, missingFor(auth)
	}
	if err != nil {
		return zero, err
	}

	prior, scheme, kind, receipt, err := replayLookup(ctx, q, auth.Principal, r.RequestID)
	if err == nil {
		if prior != digest || scheme != taskSourceCorrectionDigest || kind != "task_source_correction" {
			return zero, model.ErrConflict
		}
		var version int64
		if err := json.Unmarshal([]byte(receipt), &version); err != nil {
			return zero, err
		}
		if version != step.SourceVersion {
			err := loadPreviousTaskSource(ctx, q, &step, version)
			if err != nil {
				return zero, err
			}
		}
		if err := s.redactTaskTransition(ctx, q, auth, r.SpaceID, &step); err != nil {
			return zero, err
		}
		if step.SourceState == "" {
			return zero, model.ErrDenied
		}
		return step, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return zero, err
	}

	if step.Baseline || step.SourceVersion != r.ExpectedSourceVersion {
		return zero, model.ErrConflict
	}
	w := wctx{s: s, tx: q, auth: auth, space: r.SpaceID}
	source, conversationID, state, err := w.prepareTaskSource(ctx, &model.TaskTransitionWrite{Source: r.Source}, step.Author)
	if err != nil {
		return zero, err
	}
	body, err := json.Marshal(source)
	if err != nil {
		return zero, err
	}
	now := time.Now().UTC().Format(taskRecordedAtLayout)
	_, err = q.ExecContext(ctx, `INSERT INTO task_source_corrections(task_id,number,previous_source_version,
		previous_source_conversation_id,previous_source_event_id,previous_source_state,previous_source,author,recorded_at)
		SELECT task_id,number,source_version,source_conversation_id,source_event_id,source_state,source,?,?
		FROM task_transitions WHERE task_id=? AND number=?`, auth.Principal, now, r.TaskID, r.Number)
	if err != nil {
		return zero, err
	}
	_, err = q.ExecContext(ctx, `UPDATE task_transitions SET source=?,source_conversation_id=?,source_event_id=?,
		source_state=?,source_version=source_version+1 WHERE task_id=? AND number=?`,
		string(body), conversationID, taskSourceEventID(&source), state, r.TaskID, r.Number)
	if err != nil {
		return zero, err
	}
	step.Source, step.SourceConversationID, step.SourceState = &source, conversationID, state
	step.SourceVersion++
	if err := putReceipt(ctx, q, auth.Principal, r.RequestID, digest, taskSourceCorrectionDigest, "task_source_correction", step.SourceVersion); err != nil {
		return zero, err
	}
	if err := audit(ctx, q, auth.Principal, "task.source.correct", r.TaskID); err != nil {
		return zero, err
	}
	if err := s.redactTaskTransition(ctx, q, auth, r.SpaceID, &step); err != nil {
		return zero, err
	}
	return step, nil
}

func loadPreviousTaskSource(ctx context.Context, q querier, step *model.TaskTransition, version int64) error {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT previous_source_conversation_id,previous_source_state,previous_source
		FROM task_source_corrections WHERE task_id=? AND number=? AND previous_source_version=?`, step.Ref.ID, step.Number, version).
		Scan(&step.SourceConversationID, &step.SourceState, &raw)
	if err != nil {
		return err
	}
	step.SourceVersion, step.Source = version, nil
	return json.Unmarshal(raw, &step.Source)
}

func (s *Store) taskSourceCorrections(ctx context.Context, q querier, auth model.Auth, space string, step model.TaskTransition) ([]model.TaskSourceCorrection, error) {
	rows, err := q.QueryContext(ctx, `SELECT previous_source_version,previous_source_conversation_id,previous_source_state,
		previous_source,author,recorded_at FROM task_source_corrections WHERE task_id=? AND number=?
		ORDER BY previous_source_version DESC`, step.Ref.ID, step.Number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var corrections []model.TaskSourceCorrection
	for rows.Next() {
		var c model.TaskSourceCorrection
		var raw []byte
		var at string
		err := rows.Scan(&c.PreviousSourceVersion, &c.PreviousSourceConversationID, &c.PreviousSourceState, &raw, &c.Author, &at)
		if err != nil {
			return nil, err
		}
		if c.RecordedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c.PreviousSource); err != nil {
			return nil, err
		}
		corrections = append(corrections, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	visible := corrections[:0]
	for _, c := range corrections {
		previous := model.TaskTransition{Source: c.PreviousSource, SourceConversationID: c.PreviousSourceConversationID}
		previous.SourceState = c.PreviousSourceState
		if err := s.redactTaskTransition(ctx, q, auth, space, &previous); err != nil {
			return nil, err
		}
		if previous.SourceState == "" {
			continue
		}
		c.PreviousSource, c.PreviousSourceConversationID, c.PreviousSourceUnavailable = previous.Source, previous.SourceConversationID, previous.SourceUnavailable
		visible = append(visible, c)
	}
	return visible, nil
}
