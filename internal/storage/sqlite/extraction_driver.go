package sqlite

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// ListJobWork returns every work record the job owns (its stored tasks), ordered by
// conversation, ordinal and work key. It reads only durable rows: no source, no recut.
func (s *Store) ListJobWork(ctx context.Context, auth model.Auth, jobID string) ([]model.WorkRecord, error) {
	var out []model.WorkRecord
	err := s.snapshot(ctx, func(c querier) error {
		if _, err := s.authJob(ctx, c, auth, jobID, false); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, `SELECT w.work_key FROM extraction_tasks t JOIN extraction_work w ON w.work_key=t.work_key WHERE t.job_id=? ORDER BY w.conversation_id,w.ordinal,w.work_key`, jobID)
		if err != nil {
			return err
		}
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range keys {
			w, err := loadWork(ctx, c, k)
			if err != nil {
				return err
			}
			out = append(out, w.record())
		}
		return nil
	})
	return out, err
}

// RecordJobPlan stores the windows the job planned for one conversation under its own config
// (idempotent; a later, different cut of a changed source adds to the plan).
func (s *Store) RecordJobPlan(ctx context.Context, auth model.Auth, jobID, conversationID string, wins []model.WindowRef) error {
	return s.txn(ctx, "job_plan", func(c querier) error {
		if _, err := s.authJob(ctx, c, auth, jobID, true); err != nil {
			return err
		}
		for _, w := range wins {
			if _, err := c.ExecContext(ctx, "INSERT OR IGNORE INTO extraction_job_plan(job_id,conversation_id,window_key,ordinal) VALUES(?,?,?,?)", jobID, conversationID, string(w.Key), w.Ordinal); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordedSourceDigests lists the distinct source digests under which any window of the
// conversation was installed (or an installation was started), under any job or config.
func (s *Store) RecordedSourceDigests(ctx context.Context, auth model.Auth, space, conversationID string) ([]string, error) {
	var out []string
	err := s.snapshot(ctx, func(c querier) error {
		if err := s.authorizeSpace(ctx, auth, space, false, conversationID); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, "SELECT DISTINCT source_digest FROM extraction_window_install WHERE space_id=? AND principal=? AND conversation_id=? AND source_digest<>'' ORDER BY source_digest", space, auth.Principal, conversationID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// RecordWindowReason stores the reason of the latest refusal of a window on its work row. An
// installed window (applied, empty_applied) keeps its state and an empty reason; any later
// success clears the reason again. It never changes a state, an epoch or an outcome.
func (s *Store) RecordWindowReason(ctx context.Context, auth model.Auth, we model.WorkEpoch, reason model.ReasonCode) error {
	if err := we.Validate(); err != nil {
		return err
	}
	return s.txn(ctx, "window_reason", func(c querier) error {
		w, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if w.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, w.Space, true, we.WorkKey); err != nil {
			return err
		}
		if w.CurrentEpoch != we.Epoch {
			return nil // a superseded epoch keeps whatever its successor says
		}
		switch model.WorkState(w.State) {
		case model.WorkApplied, model.WorkEmptyApplied:
			return nil
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_work SET reason=? WHERE work_key=? AND current_epoch=?", string(reason), we.WorkKey, we.Epoch)
		return err
	})
}
