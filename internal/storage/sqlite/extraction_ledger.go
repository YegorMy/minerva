package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/money"
)

// markUnknown is the CAS recovery of an attempt whose claim holder lost its lease: the attempt
// becomes an explicit unknown and its reserve stays held. It only acts on status 'intent'.
func markUnknown(ctx context.Context, c querier, att attemptRow, now time.Time) error {
	job, err := loadJob(ctx, c, att.JobID)
	if err != nil {
		return err
	}
	lg, err := money.LoadBudget(ctx, c, job.LedgerID)
	if err != nil {
		return err
	}
	res, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET status='unknown',error_code='lease_expired',disposition=?,finished_at=? WHERE id=? AND status='intent'", string(model.ReasonWindowUnknown), ts(now), att.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if err := money.Finish(ctx, c, lg, paidAttempt(job, att), model.AttemptResult{AttemptID: att.ID, Status: "unknown"}); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "UPDATE extraction_work SET state=? WHERE work_key=? AND current_epoch=? AND state='claimed'", string(model.WorkUnknown), att.WorkKey, att.Epoch)
	return err
}

// recoverExpired converts every dangling attempt (status intent) whose claim holder's lease has
// expired into unknown. principal "" means every principal (Open-time recovery).
func recoverExpired(ctx context.Context, c querier, principal string, now time.Time) (int, error) {
	rows, err := c.QueryContext(ctx, `SELECT `+attemptColsA+` FROM extraction_attempts a JOIN extraction_jobs j ON j.id=a.job_id
 WHERE a.status='intent' AND (j.lease_expires_at IS NULL OR j.lease_expires_at<=?) AND (?='' OR j.principal=?)`, ts(now), principal, principal)
	if err != nil {
		return 0, err
	}
	var atts []attemptRow
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		atts = append(atts, a)
	}
	rows.Close()
	for _, a := range atts {
		if err := markUnknown(ctx, c, a, now); err != nil {
			return 0, err
		}
	}
	return len(atts), nil
}

const attemptColsA = "a.id,a.job_id,a.work_key,a.epoch,a.n,a.runner_fingerprint,a.status,a.error_code,a.output_sha,a.accepted,a.disposition,a.usage_json,a.claim_seq,a.reserve_pico,a.guard_sha,a.result_sha,a.late_result_sha"

// RecoverExpired is the exported form of the recovery for one principal.
func (s *Store) RecoverExpired(ctx context.Context, auth model.Auth) (int, error) {
	if auth.Principal == "" {
		return 0, model.ErrDenied
	}
	n := 0
	err := s.txn(ctx, "recover", func(c querier) error {
		var err error
		n, err = recoverExpired(ctx, c, auth.Principal, time.Now())
		return err
	})
	return n, err
}

func (s *Store) recoverAll(ctx context.Context) error {
	return s.txn(ctx, "recover", func(c querier) error {
		_, err := recoverExpired(ctx, c, "", time.Now())
		return err
	})
}

func (s *Store) LedgerTotals(ctx context.Context, auth model.Auth, ledgerID string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	err := s.snapshot(ctx, func(c querier) error {
		lg, err := money.LoadBudget(ctx, c, ledgerID)
		if err != nil {
			return err
		}
		if lg.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, lg.Space, false, ledgerID); err != nil {
			return err
		}
		t, err = money.Totals(ctx, c, ledgerID)
		return err
	})
	return t, err
}

// LedgerTotalsInSpace selects one ledger without including other paid stages.
func (s *Store) LedgerTotalsInSpace(ctx context.Context, auth model.Auth, space, ledgerID string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	if err := s.authorizeSpace(ctx, auth, space, false, ledgerID); err != nil {
		return t, err
	}
	err := s.snapshot(ctx, func(c querier) error {
		lg, err := money.LoadBudget(ctx, c, ledgerID)
		if err != nil {
			return err
		}
		if lg.Space != space || lg.Principal != auth.Principal {
			return model.ErrDenied
		}
		t, err = money.Totals(ctx, c, ledgerID)
		return err
	})
	return t, err
}

// SpaceLedgerTotals sums every extraction ledger of one space (a store may hold several paid stages).
func (s *Store) SpaceLedgerTotals(ctx context.Context, auth model.Auth, space string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	if err := s.authorizeSpace(ctx, auth, space, false, "space-ledgers"); err != nil {
		return t, err
	}
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		t, err = money.SpaceTotals(ctx, c, space)
		return err
	})
	return t, err
}

// ReconcileLedger records an operator decision about an unknown attempt: append-only, CAS on
// the attempt's last state row, idempotent per OperationID.
func (s *Store) ReconcileLedger(ctx context.Context, auth model.Auth, req model.ReconcileRequest) (model.ReconcileResult, error) {
	if err := req.Validate(); err != nil {
		return model.ReconcileResult{}, err
	}
	if !auth.Owner || auth.Principal == "" {
		return model.ReconcileResult{}, model.ErrDenied
	}
	var out model.ReconcileResult
	err := s.txn(ctx, "reconcile", func(c querier) error {
		lg, err := money.LoadBudget(ctx, c, req.LedgerID)
		if err != nil {
			return err
		}
		var attLedger string
		var reserve int64
		var jobID string
		err = c.QueryRowContext(ctx, "SELECT j.ledger_id,a.reserve_pico,a.job_id FROM extraction_attempts a JOIN extraction_jobs j ON j.id=a.job_id WHERE a.id=?", req.AttemptID).Scan(&attLedger, &reserve, &jobID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && attLedger != req.LedgerID) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		out, err = money.Reconcile(ctx, c, lg, money.Attempt{ID: req.AttemptID, JobID: jobID, PriceTable: lg.PriceTable, ReservePico: reserve}, req)
		return err
	})
	return out, err
}

func paidAttempt(job jobRow, att attemptRow) money.Attempt {
	return money.Attempt{ID: att.ID, JobID: job.ID, PriceTable: job.PriceTable, ReservePico: att.ReservePico}
}
