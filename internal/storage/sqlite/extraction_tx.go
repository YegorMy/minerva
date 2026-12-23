package sqlite

// RFC-014 P2.1 jobs core: shared transaction helpers and row loaders. Every mutation is one
// BEGIN IMMEDIATE transaction, so checks and effects are atomic across independent handles to
// the same database file, not only under this Store's mutex.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/runner"
)

const tsFmt = "2006-01-02T15:04:05.000000000Z" // fixed width: lexicographic order is time order

func ts(t time.Time) string { return t.UTC().Format(tsFmt) }

func parseTS(s string) time.Time {
	t, err := time.Parse(tsFmt, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// txn runs fn inside BEGIN IMMEDIATE ... COMMIT. fn returning an error rolls back; a business
// refusal that must still commit its accounting returns nil and reports through a closure.
func (s *Store) txn(ctx context.Context, op string, fn func(c querier) error) error {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	rollback := func() { conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }
	if err := fn(conn); err != nil {
		rollback()
		return err
	}
	if s.faultBeforeCommit != nil {
		if err := s.faultBeforeCommit(op); err != nil {
			rollback()
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return err
	}
	if s.faultAfterCommit != nil {
		if err := s.faultAfterCommit(op); err != nil {
			return err
		}
	}
	return nil
}

// readerSnapshot shares the owner's read-only WAL pool. The read barrier keeps
// deletion/quarantine and Close ordered with the entire read. Ordinary imports
// and primary-connection searches can run throughout the snapshot.
func (s *Store) readerSnapshot(ctx context.Context, read func(querier) error) error {
	return s.poolSnapshot(ctx, "", func(q querier, _ bool) error { return read(q) })
}

// poolSnapshot runs a read in the scan pool for a non-empty scanKind (lexical,
// dense), else in the short-read pool. pooled is false when there is no pool and
// the read ran on the primary connection holding s.mu, which it must not retake.
func (s *Store) poolSnapshot(ctx context.Context, scanKind string, read func(q querier, pooled bool) error) error {
	s.readerAccess.RLock()
	defer s.readerAccess.RUnlock()
	if s.quarantined {
		return model.ErrDenied
	}
	db := s.readerDB
	if scanKind != "" {
		db = s.scanDB
	}
	if db == nil {
		return s.snapshot(ctx, func(q querier) error { return read(q, false) }) // standalone read-only handle, or closed store
	}
	done := func() {}
	if scanKind != "" {
		done = ownertrace.From(ctx).Branch("scan_wait_" + scanKind)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	done()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx, true)
}

// snapshot runs fn in one read snapshot.
func (s *Store) snapshot(ctx context.Context, fn func(c querier) error) error {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func reasoned(class error, r model.ReasonCode) error { return model.Reasoned(class, r) }
func stale(r model.ReasonCode) error                 { return &model.StaleError{Reason: r} }

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func digestJSON(v any) string {
	b, _ := json.Marshal(v)
	return shaHex(b)
}

// ---------------------------------------------------------------- rows

type jobRow struct {
	ID, Space, Principal, ConfigID, LedgerID, PriceTable string
	LeaseOwner                                           string
	LeaseExp                                             string
	LeaseTerm                                            int64
}

func (j jobRow) live(now time.Time) bool { return j.LeaseOwner != "" && j.LeaseExp > ts(now) }

func loadJob(ctx context.Context, c querier, id string) (jobRow, error) {
	var j jobRow
	var owner, exp sql.NullString
	err := c.QueryRowContext(ctx, "SELECT id,space_id,principal,config_id,ledger_id,price_table_id,lease_owner,lease_expires_at,lease_term FROM extraction_jobs WHERE id=?", id).
		Scan(&j.ID, &j.Space, &j.Principal, &j.ConfigID, &j.LedgerID, &j.PriceTable, &owner, &exp, &j.LeaseTerm)
	if errors.Is(err, sql.ErrNoRows) {
		return j, model.ErrNotFound
	}
	j.LeaseOwner, j.LeaseExp = owner.String, exp.String
	return j, err
}

// authJob loads a job and requires that auth is its principal and may act in its space.
func (s *Store) authJob(ctx context.Context, c querier, auth model.Auth, jobID string, write bool) (jobRow, error) {
	j, err := loadJob(ctx, c, jobID)
	if err != nil {
		return j, err
	}
	if j.Principal != auth.Principal {
		return jobRow{}, model.ErrDenied
	}
	return j, s.authorizeSpace(ctx, auth, j.Space, write, jobID)
}

func (s *Store) authorizeSpace(ctx context.Context, auth model.Auth, space string, write bool, object string) error {
	op := policy.MemoryHistory
	if write {
		op = policy.MemoryWrite
	}
	return s.authorize(ctx, auth, space, op, object)
}

type workRow struct {
	Key, Space, Principal, Conversation, WindowKey, ConfigID, State, Reason, SetID string
	Ordinal                                                                        int
	CurrentEpoch                                                                   int64
}

func loadWork(ctx context.Context, c querier, key string) (workRow, error) {
	var w workRow
	err := c.QueryRowContext(ctx, "SELECT work_key,space_id,principal,conversation_id,window_key,config_id,ordinal,current_epoch,state,reason,set_id FROM extraction_work WHERE work_key=?", key).
		Scan(&w.Key, &w.Space, &w.Principal, &w.Conversation, &w.WindowKey, &w.ConfigID, &w.Ordinal, &w.CurrentEpoch, &w.State, &w.Reason, &w.SetID)
	if errors.Is(err, sql.ErrNoRows) {
		return w, model.ErrNotFound
	}
	return w, err
}

func (w workRow) record() model.WorkRecord {
	return model.WorkRecord{WorkSpec: model.WorkSpec{WorkKey: w.Key, SpaceID: w.Space, Principal: w.Principal, ConversationID: w.Conversation,
		WindowKey: model.WindowKey(w.WindowKey), ConfigID: w.ConfigID, Ordinal: w.Ordinal}, CurrentEpoch: w.CurrentEpoch, State: model.WorkState(w.State),
		Reason: model.ReasonCode(w.Reason), SetID: w.SetID}
}

type epochRow struct {
	WorkKey                       string
	Epoch, ClaimSeq               int64
	State, ClaimJob, ClaimAttempt string
	GuardSHA, GuardJSON           string
	SelectedAttempt, SelectedSHA  string
}

func loadEpoch(ctx context.Context, c querier, key string, epoch int64) (epochRow, error) {
	var e epochRow
	var cj, ca, sa, ss sql.NullString
	err := c.QueryRowContext(ctx, "SELECT work_key,epoch,state,claim_seq,claim_job_id,claim_attempt_id,guard_sha,guard_json,selected_attempt_id,selected_output_sha FROM extraction_epochs WHERE work_key=? AND epoch=?", key, epoch).
		Scan(&e.WorkKey, &e.Epoch, &e.State, &e.ClaimSeq, &cj, &ca, &e.GuardSHA, &e.GuardJSON, &sa, &ss)
	if errors.Is(err, sql.ErrNoRows) {
		return e, model.ErrNotFound
	}
	e.ClaimJob, e.ClaimAttempt, e.SelectedAttempt, e.SelectedSHA = cj.String, ca.String, sa.String, ss.String
	return e, err
}

type attemptRow struct {
	ID, JobID, WorkKey                                                          string
	Epoch                                                                       int64
	N                                                                           int
	Fingerprint, Status, ErrorCode, OutputSHA, Disposition, UsageJSON, GuardSHA string
	ResultSHA, LateResultSHA                                                    string
	Accepted                                                                    bool
	ClaimSeq, ReservePico                                                       int64
}

const attemptCols = "id,job_id,work_key,epoch,n,runner_fingerprint,status,error_code,output_sha,accepted,disposition,usage_json,claim_seq,reserve_pico,guard_sha,result_sha,late_result_sha"

func scanAttempt(sc interface{ Scan(...any) error }) (attemptRow, error) {
	var a attemptRow
	var out sql.NullString
	var acc int
	err := sc.Scan(&a.ID, &a.JobID, &a.WorkKey, &a.Epoch, &a.N, &a.Fingerprint, &a.Status, &a.ErrorCode, &out, &acc, &a.Disposition, &a.UsageJSON, &a.ClaimSeq, &a.ReservePico, &a.GuardSHA, &a.ResultSHA, &a.LateResultSHA)
	a.OutputSHA, a.Accepted = out.String, acc != 0
	return a, err
}

func loadAttempt(ctx context.Context, c querier, id string) (attemptRow, error) {
	a, err := scanAttempt(c.QueryRowContext(ctx, "SELECT "+attemptCols+" FROM extraction_attempts WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, model.ErrNotFound
	}
	return a, err
}

func (a attemptRow) record() model.AttemptRecord {
	var u runner.Usage
	_ = json.Unmarshal([]byte(a.UsageJSON), &u)
	return model.AttemptRecord{ID: a.ID, JobID: a.JobID, WorkEpoch: model.WorkEpoch{WorkKey: a.WorkKey, Epoch: a.Epoch}, N: a.N, Fingerprint: a.Fingerprint,
		Status: a.Status, ErrorCode: a.ErrorCode, OutputSHA: a.OutputSHA, Accepted: a.Accepted, Disposition: a.Disposition, Usage: u}
}

func attemptsOf(ctx context.Context, c querier, key string, epoch int64) ([]attemptRow, error) {
	rows, err := c.QueryContext(ctx, "SELECT "+attemptCols+" FROM extraction_attempts WHERE work_key=? AND epoch=? ORDER BY n", key, epoch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func taskExists(ctx context.Context, c querier, jobID, workKey string) (bool, error) {
	var n int
	err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_tasks WHERE job_id=? AND work_key=?", jobID, workKey).Scan(&n)
	return n > 0, err
}

// sortedUnique returns the sorted distinct strings.
func sortedUnique(in []string) []string {
	m := map[string]bool{}
	for _, s := range in {
		m[s] = true
	}
	out := make([]string, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
