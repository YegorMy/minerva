package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// The ledger is append-only. Every row carries its own deltas (calls, metered pico-USD, open
// reserve, unknown reserve, unknown attempts); totals are plain sums. Accounting per attempt:
//
//	reserve   +1 call (subscription), +R open reserve
//	settle    -R open reserve, +known cost            (idempotent per ledger, attempt, kind)
//	unknown   -R open reserve, +R unknown reserve, +1 unknown attempt
//	settle    operation_id='late': +cost only (late usage after recovery; reserve NOT released)
//	reconcile operator decision, the only thing that releases an unknown reserve

type ledgerRow struct {
	ID, Principal, Space, Mode, PriceTable string
	Limits                                 model.BudgetLimits
}

func loadLedger(ctx context.Context, c querier, id string) (ledgerRow, error) {
	var l ledgerRow
	var maxCalls, maxPico, maxUnk sql.NullInt64
	err := c.QueryRowContext(ctx, "SELECT ledger_id,principal,space_id,mode,max_calls,max_metered_pico,max_unknown_attempts,max_calls_per_work,price_table_id FROM extraction_ledgers WHERE ledger_id=?", id).
		Scan(&l.ID, &l.Principal, &l.Space, &l.Mode, &maxCalls, &maxPico, &maxUnk, &l.Limits.MaxCallsPerWork, &l.PriceTable)
	if errors.Is(err, sql.ErrNoRows) {
		return l, model.ErrNotFound
	}
	l.Limits.Mode = l.Mode
	l.Limits.MaxCalls, l.Limits.MaxMeteredPico, l.Limits.MaxUnknownAttempts = nullCap(maxCalls), nullCap(maxPico), nullCap(maxUnk)
	return l, err
}

func sumTotals(ctx context.Context, c querier, ledger string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	err := c.QueryRowContext(ctx, `SELECT coalesce(sum(d_calls),0),coalesce(sum(d_metered_pico),0),coalesce(sum(d_unknown_attempts),0),coalesce(sum(d_open_pico),0),coalesce(sum(d_unknown_pico),0)
 FROM extraction_ledger WHERE ledger_id=?`, ledger).Scan(&t.SubscriptionCalls, &t.MeteredPicoUSD, &t.UnknownAttempts, &t.OpenReservedPico, &t.UnknownReservedPico)
	if err != nil {
		return t, reasoned(model.ErrConflict, model.ReasonBudgetUnknown) // unreadable or overflowing ledger fails closed
	}
	return t, nil
}

type ledgerInsert struct {
	LedgerID, JobID, AttemptID, Kind                    string
	DCalls, DMetered, DOpen, DUnknown, DUnknownAttempts int64
	Usage                                               runner.Usage
	PriceTable, OperationID, Decision, PayloadSHA       string
	ExpectedSeq                                         *int64
}

func insertLedger(ctx context.Context, c querier, r ledgerInsert) (int64, error) {
	u, _ := json.Marshal(r.Usage)
	res, err := c.ExecContext(ctx, `INSERT INTO extraction_ledger(ledger_id,job_id,attempt_id,kind,d_calls,d_metered_pico,d_open_pico,d_unknown_pico,d_unknown_attempts,usage_json,price_table_id,at,operation_id,decision,payload_sha,expected_seq)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.LedgerID, r.JobID, r.AttemptID, r.Kind, r.DCalls, r.DMetered, r.DOpen, r.DUnknown, r.DUnknownAttempts, string(u), r.PriceTable, ts(time.Now()), r.OperationID, r.Decision, r.PayloadSHA, r.ExpectedSeq)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// settleFresh accounts the first result of an attempt that was still at intent.
func settleFresh(ctx context.Context, c querier, job jobRow, lg ledgerRow, att attemptRow, res model.AttemptResult) error {
	var reserves int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reserve'", lg.ID, att.ID).Scan(&reserves); err != nil || reserves != 1 {
		return reasoned(model.ErrConflict, model.ReasonBudgetUnknown) // attempt without reserve: integrity failure
	}
	ins := ledgerInsert{LedgerID: lg.ID, JobID: job.ID, AttemptID: att.ID, Usage: res.Usage, PriceTable: job.PriceTable, DOpen: -att.ReservePico}
	if res.Status == "unknown" || (lg.Mode == model.BudgetMetered && res.Cost == nil) {
		ins.Kind, ins.DUnknown, ins.DUnknownAttempts = model.LedgerUnknown, att.ReservePico, 1
		if res.Status == "unknown" && res.Cost != nil {
			ins.DMetered = *res.Cost // known cost of an unknown outcome is booked once; the reserve stays held
		}
	} else {
		ins.Kind = model.LedgerSettle
		if res.Cost != nil {
			ins.DMetered = *res.Cost
		}
	}
	_, err := insertLedger(ctx, c, ins)
	return err
}

// markUnknown is the CAS recovery of an attempt whose claim holder lost its lease: the attempt
// becomes an explicit unknown and its reserve stays held. It only acts on status 'intent'.
func markUnknown(ctx context.Context, c querier, att attemptRow, now time.Time) error {
	job, err := loadJob(ctx, c, att.JobID)
	if err != nil {
		return err
	}
	lg, err := loadLedger(ctx, c, job.LedgerID)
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
	if err := settleFresh(ctx, c, job, lg, att, model.AttemptResult{AttemptID: att.ID, Status: "unknown"}); err != nil {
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
		lg, err := loadLedger(ctx, c, ledgerID)
		if err != nil {
			return err
		}
		if lg.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, lg.Space, false, ledgerID); err != nil {
			return err
		}
		t, err = sumTotals(ctx, c, ledgerID)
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
		lg, err := loadLedger(ctx, c, ledgerID)
		if err != nil {
			return err
		}
		if lg.Space != space || lg.Principal != auth.Principal {
			return model.ErrDenied
		}
		t, err = sumTotals(ctx, c, ledgerID)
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
		return c.QueryRowContext(ctx, `SELECT coalesce(sum(l.d_calls),0),coalesce(sum(l.d_metered_pico),0),coalesce(sum(l.d_unknown_attempts),0),coalesce(sum(l.d_open_pico),0),coalesce(sum(l.d_unknown_pico),0)
 FROM extraction_ledger l JOIN extraction_ledgers g ON g.ledger_id=l.ledger_id WHERE g.space_id=?`, space).
			Scan(&t.SubscriptionCalls, &t.MeteredPicoUSD, &t.UnknownAttempts, &t.OpenReservedPico, &t.UnknownReservedPico)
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
	payload := digestJSON(req)
	var out model.ReconcileResult
	err := s.txn(ctx, "reconcile", func(c querier) error {
		lg, err := loadLedger(ctx, c, req.LedgerID)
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
		var seq int64
		var psha string
		err = c.QueryRowContext(ctx, "SELECT seq,payload_sha FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reconcile' AND operation_id=?", req.LedgerID, req.AttemptID, req.OperationID).Scan(&seq, &psha)
		if err == nil {
			if psha != payload {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			out = model.ReconcileResult{Seq: seq, Replayed: true}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var kind, decision string
		err = c.QueryRowContext(ctx, "SELECT kind,seq,decision FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND NOT (kind='settle' AND operation_id='late') ORDER BY seq DESC LIMIT 1", req.LedgerID, req.AttemptID).Scan(&kind, &seq, &decision)
		if err != nil {
			return model.ErrConflict
		}
		if kind != req.ExpectedKind || seq != req.ExpectedSeq {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // stale CAS
		}
		if !(kind == model.LedgerUnknown || (kind == model.LedgerReconcile && decision == model.ReconcileStillUnknown)) {
			return model.ErrConflict // not an unresolved unknown
		}
		// everything already accounted for this attempt (unknown row, late rows, earlier decisions)
		var late int64
		if err := c.QueryRowContext(ctx, "SELECT coalesce(sum(d_metered_pico),0) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=?", req.LedgerID, req.AttemptID).Scan(&late); err != nil {
			return err
		}
		ins := ledgerInsert{LedgerID: req.LedgerID, JobID: jobID, AttemptID: req.AttemptID, Kind: model.LedgerReconcile, OperationID: req.OperationID,
			Decision: req.Decision, PayloadSHA: payload, PriceTable: lg.PriceTable, ExpectedSeq: &req.ExpectedSeq}
		switch req.Decision {
		case model.ReconcileKnownCost:
			ins.DUnknown, ins.DUnknownAttempts, ins.DMetered = -reserve, -1, *req.MeteredPicoUSD-late
			if lg.Mode == model.BudgetSubscription {
				ins.DCalls = req.SubscriptionCalls - 1
			}
		case model.ReconcileNoCall:
			ins.DUnknown, ins.DUnknownAttempts, ins.DMetered = -reserve, -1, -late
			if lg.Mode == model.BudgetSubscription {
				ins.DCalls = -1
			}
		}
		newSeq, err := insertLedger(ctx, c, ins)
		out = model.ReconcileResult{Seq: newSeq}
		return err
	})
	return out, err
}

func nullCap(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func capArg(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
