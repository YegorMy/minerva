package money

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// SQL is the transaction surface shared by native Store and experiment run accounting.
// Accounting never starts or commits a transaction: the work owner does both.
type SQL interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Budget is the immutable policy stored beside the paid work.
type Budget struct {
	ID, Principal, Space, Mode, PriceTable string
	Limits                                 model.BudgetLimits
}

func LoadBudget(ctx context.Context, c SQL, id string) (Budget, error) {
	var l Budget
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

func Totals(ctx context.Context, c SQL, ledger string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	err := c.QueryRowContext(ctx, `SELECT coalesce(sum(d_calls),0),coalesce(sum(d_metered_pico),0),coalesce(sum(d_unknown_attempts),0),coalesce(sum(d_open_pico),0),coalesce(sum(d_unknown_pico),0)
 FROM extraction_ledger WHERE ledger_id=?`, ledger).Scan(&t.SubscriptionCalls, &t.MeteredPicoUSD, &t.UnknownAttempts, &t.OpenReservedPico, &t.UnknownReservedPico)
	if err != nil {
		return t, model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown) // unreadable or overflowing ledger fails closed
	}
	return t, nil
}

type entry struct {
	LedgerID, JobID, AttemptID, Kind                    string
	DCalls, DMetered, DOpen, DUnknown, DUnknownAttempts int64
	Usage                                               runner.Usage
	PriceTable, OperationID, Decision, PayloadSHA       string
	ExpectedSeq                                         *int64
}

func appendEntry(ctx context.Context, c SQL, r entry) (int64, error) {
	u, _ := json.Marshal(r.Usage)
	res, err := c.ExecContext(ctx, `INSERT INTO extraction_ledger(ledger_id,job_id,attempt_id,kind,d_calls,d_metered_pico,d_open_pico,d_unknown_pico,d_unknown_attempts,usage_json,price_table_id,at,operation_id,decision,payload_sha,expected_seq)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.LedgerID, r.JobID, r.AttemptID, r.Kind, r.DCalls, r.DMetered, r.DOpen, r.DUnknown, r.DUnknownAttempts, string(u), r.PriceTable, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), r.OperationID, r.Decision, r.PayloadSHA, r.ExpectedSeq)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func nullCap(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// EnsureBudget pins the first policy; later work must use the same owner and limits.
// The caller validates the policy and authorizes the work before entering its transaction.
func EnsureBudget(ctx context.Context, c SQL, want Budget) error {
	lg, err := LoadBudget(ctx, c, want.ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		b := want.Limits
		_, err = c.ExecContext(ctx, `INSERT INTO extraction_ledgers(ledger_id,principal,space_id,mode,max_calls,max_metered_pico,max_unknown_attempts,max_calls_per_work,price_table_id)
 VALUES(?,?,?,?,?,?,?,?,?)`, want.ID, want.Principal, want.Space, b.Mode, nullableInt64(b.MaxCalls), nullableInt64(b.MaxMeteredPico), nullableInt64(b.MaxUnknownAttempts), b.MaxCallsPerWork, want.PriceTable)
		return err
	case err != nil:
		return err
	default:
		if lg.Principal != want.Principal || lg.Space != want.Space {
			return model.ErrDenied
		}
		if !lg.Limits.Equal(want.Limits) || lg.PriceTable != want.PriceTable {
			return model.Reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
		}
		return nil
	}
}

// Admit applies the one budget policy, including the native no-unpriced-reserve rule.
func (b Budget) Admit(t model.LedgerTotals, callsOnWork int, priceKnown bool, reservePico int64) model.ReasonCode {
	if b.Mode == model.BudgetMetered && reservePico == 0 {
		return model.ReasonBudgetUnknown
	}
	return b.Limits.Admit(t, callsOnWork, priceKnown, reservePico)
}

// Attempt carries only the paid attempt's identity and pinned reservation.
// ReservePico comes from the durable attempt; PriceTable comes from its pinned job.
// Work state, authorization and publication remain with its owner.
type Attempt struct {
	ID, JobID, PriceTable string
	ReservePico           int64
}

// Reserve appends one durable reservation inside the attempt's creation transaction.
func Reserve(ctx context.Context, c SQL, b Budget, a Attempt) error {
	r := entry{LedgerID: b.ID, JobID: a.JobID, AttemptID: a.ID, Kind: model.LedgerReserve, DOpen: a.ReservePico, PriceTable: a.PriceTable}
	if b.Mode == model.BudgetSubscription {
		r.DCalls = 1
	}
	_, err := appendEntry(ctx, c, r)
	return err
}

// Finish accounts the first result. Unknown reserves stay held until reconciliation.
func Finish(ctx context.Context, c SQL, lg Budget, att Attempt, res model.AttemptResult) error {
	var reserves int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reserve'", lg.ID, att.ID).Scan(&reserves); err != nil || reserves != 1 {
		return model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown) // attempt without reserve: integrity failure
	}
	_, err := appendEntry(ctx, c, resultEntry(lg, att, res))
	return err
}

func resultEntry(lg Budget, att Attempt, res model.AttemptResult) entry {
	ins := entry{LedgerID: lg.ID, JobID: att.JobID, AttemptID: att.ID, Usage: res.Usage, PriceTable: att.PriceTable, DOpen: -att.ReservePico}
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
	return ins
}

// RecordLate books measured late usage once, without releasing an unknown reserve.
func RecordLate(ctx context.Context, c SQL, lg Budget, att Attempt, res model.AttemptResult) error {
	var decided int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reconcile' AND decision IN ('known_cost','no_call')", lg.ID, att.ID).Scan(&decided); err != nil {
		return err
	}
	if decided == 0 && res.Cost != nil {
		if _, err := appendEntry(ctx, c, entry{LedgerID: lg.ID, JobID: att.JobID, AttemptID: att.ID, Kind: model.LedgerSettle, OperationID: "late",
			DMetered: *res.Cost, Usage: res.Usage, PriceTable: att.PriceTable}); err != nil {
			return err
		}
	}
	return nil
}

// Reconcile applies a validated operator request for an attempt whose budget membership
// the caller has checked, using its durable reserve and pinned budget price table.
// Replay, CAS and signed deltas are append-only in its transaction.
func Reconcile(ctx context.Context, c SQL, lg Budget, att Attempt, req model.ReconcileRequest) (model.ReconcileResult, error) {
	raw, _ := json.Marshal(req)
	hash := sha256.Sum256(raw)
	payload := hex.EncodeToString(hash[:])
	var out model.ReconcileResult
	var seq int64
	var psha string
	err := c.QueryRowContext(ctx, "SELECT seq,payload_sha FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reconcile' AND operation_id=?", req.LedgerID, req.AttemptID, req.OperationID).Scan(&seq, &psha)
	if err == nil {
		if psha != payload {
			return out, model.Reasoned(model.ErrConflict, model.ReasonRequestConflict)
		}
		out = model.ReconcileResult{Seq: seq, Replayed: true}
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	var kind, decision string
	err = c.QueryRowContext(ctx, "SELECT kind,seq,decision FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND NOT (kind='settle' AND operation_id='late') ORDER BY seq DESC LIMIT 1", req.LedgerID, req.AttemptID).Scan(&kind, &seq, &decision)
	if err != nil {
		return out, model.ErrConflict
	}
	if kind != req.ExpectedKind || seq != req.ExpectedSeq {
		return out, model.Reasoned(model.ErrConflict, model.ReasonRequestConflict) // stale CAS
	}
	if !(kind == model.LedgerUnknown || (kind == model.LedgerReconcile && decision == model.ReconcileStillUnknown)) {
		return out, model.ErrConflict // not an unresolved unknown
	}
	// everything already accounted for this attempt (unknown row, late rows, earlier decisions)
	var late int64
	if err := c.QueryRowContext(ctx, "SELECT coalesce(sum(d_metered_pico),0) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=?", req.LedgerID, req.AttemptID).Scan(&late); err != nil {
		return out, err
	}
	ins := entry{LedgerID: req.LedgerID, JobID: att.JobID, AttemptID: req.AttemptID, Kind: model.LedgerReconcile, OperationID: req.OperationID,
		Decision: req.Decision, PayloadSHA: payload, PriceTable: lg.PriceTable, ExpectedSeq: &req.ExpectedSeq}
	switch req.Decision {
	case model.ReconcileKnownCost:
		ins.DUnknown, ins.DUnknownAttempts, ins.DMetered = -att.ReservePico, -1, *req.MeteredPicoUSD-late
		if lg.Mode == model.BudgetSubscription {
			ins.DCalls = req.SubscriptionCalls - 1
		}
	case model.ReconcileNoCall:
		ins.DUnknown, ins.DUnknownAttempts, ins.DMetered = -att.ReservePico, -1, -late
		if lg.Mode == model.BudgetSubscription {
			ins.DCalls = -1
		}
	}
	newSeq, err := appendEntry(ctx, c, ins)
	out = model.ReconcileResult{Seq: newSeq}
	return out, err
}

// SpaceTotals sums the existing native ledger columns without changing their streams.
func SpaceTotals(ctx context.Context, c SQL, space string) (model.LedgerTotals, error) {
	var t model.LedgerTotals
	err := c.QueryRowContext(ctx, `SELECT coalesce(sum(l.d_calls),0),coalesce(sum(l.d_metered_pico),0),coalesce(sum(l.d_unknown_attempts),0),coalesce(sum(l.d_open_pico),0),coalesce(sum(l.d_unknown_pico),0)
 FROM extraction_ledger l JOIN extraction_ledgers g ON g.ledger_id=l.ledger_id WHERE g.space_id=?`, space).
		Scan(&t.SubscriptionCalls, &t.MeteredPicoUSD, &t.UnknownAttempts, &t.OpenReservedPico, &t.UnknownReservedPico)
	return t, err
}
