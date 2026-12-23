package money

// Run ledger functions record money beside work in laboratory SQLite databases.
// The run adapter keeps its existing combined delta column; native storage uses
// separate metered/open/unknown deltas. Both use the same monetary effects.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// Billing says how a call is paid for.
type Billing string

const (
	BillingMetered      Billing = "metered"
	BillingSubscription Billing = "subscription"
	BillingLocal        Billing = "local"
)

// Exposure is the money held or spent in a scope, in pico-USD.
type Exposure struct {
	SettledPico        int64
	UnknownReservePico int64
	OpenReservePico    int64
}

// Total is settled + unknown + open.
func (e Exposure) Total() int64 { return e.SettledPico + e.UnknownReservePico + e.OpenReservePico }

// Allows preserves the current run protocol's per-attempt stage-cap rule.
func (e Exposure) Allows(reserve, capPico int64) bool {
	return reserve >= 0 && e.Total()+reserve <= capPico
}

// AttemptCost is what the ledger knows about the money of one attempt.
type AttemptCost struct {
	AttemptID   string
	Billing     Billing
	ReservePico int64
	CostPico    int64 // meaningful only when Known
	Known       bool  // metered and settled or reconciled; subscription and local are never priced as zero
	UnknownHeld bool  // the attempt is unknown and its reserve is still held
}

var (
	ErrRunAttemptMissing    = errors.New("attempt")
	ErrRunAttemptNotUnknown = errors.New("attempt is not an unreconciled unknown")
	ErrRunLedgerRead        = errors.New("money: unreadable run ledger")
)

// RunExposure reads known spend and separate unknown/open holds in the current row format.
func RunExposure(ctx context.Context, c SQL, scope string) (Exposure, error) {
	var total, unknown, open int64
	if err := c.QueryRowContext(ctx, `SELECT COALESCE(SUM(delta_pico),0) FROM ledger WHERE stage=? AND billing='metered'`, scope).Scan(&total); err != nil {
		return Exposure{}, err
	}
	if err := c.QueryRowContext(ctx, `SELECT COALESCE(SUM(a.reserve_pico),0) FROM attempt a JOIN task t ON t.task_id=a.task_id
		WHERE t.budget_scope=? AND a.status!='running'
		AND EXISTS(SELECT 1 FROM ledger l WHERE l.attempt_id=a.id AND l.kind='unknown')
		AND NOT EXISTS(SELECT 1 FROM ledger l WHERE l.attempt_id=a.id AND l.kind='reconcile')`, scope).Scan(&unknown); err != nil {
		return Exposure{}, err
	}
	if err := c.QueryRowContext(ctx, `SELECT COALESCE(SUM(a.reserve_pico),0) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status='running'`, scope).Scan(&open); err != nil {
		return Exposure{}, err
	}
	return Exposure{SettledPico: total - unknown - open, UnknownReservePico: unknown, OpenReservePico: open}, nil
}

type runEntry struct {
	Scope, AttemptID, Kind string
	Billing                Billing
	Delta                  *int64
	Usage                  *runner.Usage
	At                     time.Time
}

func runTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func appendRunEntry(ctx context.Context, c SQL, e runEntry) error {
	if e.Usage == nil {
		_, err := c.ExecContext(ctx, `INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,at) VALUES(?,?,?,?,?,?)`, e.Scope, e.AttemptID, e.Kind, string(e.Billing), nullableInt64(e.Delta), runTimestamp(e.At))
		return err
	}
	_, err := c.ExecContext(ctx, `INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,input_tokens,output_tokens,at) VALUES(?,?,?,?,?,?,?,?)`, e.Scope, e.AttemptID, e.Kind, string(e.Billing), nullableInt64(e.Delta), nullableInt64(e.Usage.InputTokens), nullableInt64(e.Usage.OutputTokens), runTimestamp(e.At))
	return err
}

// ReserveRun is called inside the run's attempt-creation transaction.
func ReserveRun(ctx context.Context, c SQL, scope, attemptID string, billing Billing, reserve int64, now time.Time) error {
	e := runEntry{Scope: scope, AttemptID: attemptID, Kind: model.LedgerReserve, Billing: billing, At: now}
	if billing == BillingMetered {
		e.Delta = &reserve
	}
	return appendRunEntry(ctx, c, e)
}

// FinishRun retains the run protocol's cancellation and unknown-cost classification.
// It shares the native result deltas, then encodes them in the existing combined column.
func FinishRun(ctx context.Context, c SQL, scope string, billing Billing, att Attempt, res model.AttemptResult, now time.Time) error {
	switch res.Status {
	case "cancelled":
		zero := int64(0)
		res.Cost = &zero
	case "unknown":
		res.Cost = nil // the current run protocol holds the reserve without booking a partial cost
	}
	effects := resultEntry(Budget{ID: scope, Mode: string(billing)}, att, res)
	e := runEntry{Scope: scope, AttemptID: att.ID, Kind: effects.Kind, Billing: billing, Usage: &res.Usage, At: now}
	if billing == BillingMetered {
		delta := effects.DMetered + effects.DOpen + effects.DUnknown
		e.Delta = &delta
	}
	return appendRunEntry(ctx, c, e)
}

// UnknownRun records recovery's unknown marker; the original attempt keeps its reserve.
func UnknownRun(ctx context.Context, c SQL, scope, attemptID string, billing Billing, now time.Time) error {
	e := runEntry{Scope: scope, AttemptID: attemptID, Kind: model.LedgerUnknown, Billing: billing, At: now}
	if billing == BillingMetered {
		zero := int64(0)
		e.Delta = &zero
	}
	return appendRunEntry(ctx, c, e)
}

// ReconcileRun preserves the current run protocol's one decision on an unknown attempt.
func ReconcileRun(ctx context.Context, c SQL, attemptID string, costPico int64, now time.Time) error {
	var reserve int64
	var scope, billing string
	if err := c.QueryRowContext(ctx, `SELECT a.reserve_pico, t.budget_scope, (SELECT billing FROM ledger WHERE attempt_id=a.id LIMIT 1) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE a.id=?`, attemptID).Scan(&reserve, &scope, &billing); err != nil {
		return ErrRunAttemptMissing
	}
	var unk, rec int
	_ = c.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind='unknown'`, attemptID).Scan(&unk)
	_ = c.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind='reconcile'`, attemptID).Scan(&rec)
	if unk == 0 || rec > 0 || costPico < 0 {
		return ErrRunAttemptNotUnknown
	}
	e := runEntry{Scope: scope, AttemptID: attemptID, Kind: model.LedgerReconcile, Billing: Billing(billing), At: now}
	if e.Billing == BillingMetered {
		delta := costPico - reserve
		e.Delta = &delta
	}
	return appendRunEntry(ctx, c, e)
}

// RunAttemptCosts derives per-attempt cost from the stage ledger of a scope; read-only.
func RunAttemptCosts(ctx context.Context, c SQL, scope string) (map[string]AttemptCost, error) {
	rows, err := c.QueryContext(ctx, `SELECT l.attempt_id, l.kind, l.billing, l.delta_pico, a.reserve_pico FROM ledger l JOIN attempt a ON a.id=l.attempt_id WHERE l.stage=? ORDER BY l.seq`, scope)
	if err != nil {
		return nil, ErrRunLedgerRead
	}
	defer rows.Close()
	out := map[string]AttemptCost{}
	for rows.Next() {
		var id, kind, billing string
		var delta sql.NullInt64
		var reserve int64
		if err := rows.Scan(&id, &kind, &billing, &delta, &reserve); err != nil {
			return nil, err
		}
		cost := out[id]
		cost.AttemptID, cost.Billing, cost.ReservePico = id, Billing(billing), reserve
		metered := cost.Billing == BillingMetered
		switch kind {
		case model.LedgerUnknown:
			cost.UnknownHeld = metered
			cost.Known = false
		case model.LedgerSettle, model.LedgerReconcile:
			if metered && delta.Valid {
				cost.Known, cost.UnknownHeld, cost.CostPico = true, false, reserve+delta.Int64
			}
		}
		out[id] = cost
	}
	return out, rows.Err()
}

// ExportRunLedger writes the stage ledger as JSONL, one row per line, in sequence order.
func ExportRunLedger(ctx context.Context, c SQL, w io.Writer) error {
	rows, err := c.QueryContext(ctx, `SELECT seq,stage,attempt_id,kind,billing,delta_pico,input_tokens,output_tokens,at FROM ledger ORDER BY seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var stage, att, kind, billing, at string
		var delta, in, out sql.NullInt64
		if err := rows.Scan(&seq, &stage, &att, &kind, &billing, &delta, &in, &out, &at); err != nil {
			return err
		}
		m := map[string]any{"seq": seq, "stage": stage, "attempt_id": att, "kind": kind, "billing": billing, "at": at}
		if delta.Valid {
			m["delta_pico"] = delta.Int64
		}
		if in.Valid {
			m["input_tokens"] = in.Int64
		}
		if out.Valid {
			m["output_tokens"] = out.Int64
		}
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return rows.Err()
}
