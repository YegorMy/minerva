package sqlite

import (
	"context"
	"database/sql"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/money"
)

// ReadJobQueue reads only job/work/attempt/ledger metadata in one authorized snapshot.
// Captures alone remain eligible. Attempts from another job still exclude that work,
// as Batch.Prepare does; unknown attempts never become an automatic paid retry.
func (s *ReadStore) ReadJobQueue(ctx context.Context, auth model.Auth, jobID string) (model.JobQueue, error) {
	var out model.JobQueue
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		job, err := s.st.authJob(ctx, tx, auth, jobID, false)
		if err != nil {
			return err
		}
		out.JobID, out.SpaceID, out.LedgerID = job.ID, job.Space, job.LedgerID
		if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE
 WHEN coalesce(e.selected_attempt_id,'')='' AND NOT EXISTS (
 SELECT 1 FROM extraction_attempts a WHERE a.work_key=w.work_key AND a.epoch=w.current_epoch)
 THEN 1 ELSE 0 END),0)
 FROM extraction_tasks t JOIN extraction_work w ON w.work_key=t.work_key
 JOIN extraction_epochs e ON e.work_key=w.work_key AND e.epoch=w.current_epoch
 WHERE t.job_id=?`, jobID).Scan(&out.WorkWindows, &out.EligibleWindows); err != nil {
			return err
		}
		out.Ledger, err = money.Totals(ctx, tx, job.LedgerID)
		return err
	})
	if err != nil {
		return model.JobQueue{}, err
	}
	return out, nil
}
