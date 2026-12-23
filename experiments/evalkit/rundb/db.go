package rundb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/money"

	_ "modernc.org/sqlite"
)

const (
	dbFile   = "run.db"
	lockFile = "run.lock"
	timeFmt  = time.RFC3339Nano
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS run(
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, plan_sha TEXT NOT NULL,
  identity_json TEXT NOT NULL, instance_id TEXT NOT NULL,
  lease_owner TEXT, lease_expires_at TEXT);
CREATE TABLE IF NOT EXISTS task(
  task_id TEXT PRIMARY KEY, kind TEXT NOT NULL, budget_scope TEXT NOT NULL REFERENCES run(id), cell TEXT, qid_opaque TEXT NOT NULL,
  request_sha TEXT NOT NULL, state TEXT NOT NULL, claim_seq INTEGER NOT NULL DEFAULT 0, selected_attempt_id TEXT, selected_output_sha TEXT);
CREATE TABLE IF NOT EXISTS attempt(
  id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES task(task_id), n INTEGER NOT NULL, claim_seq INTEGER NOT NULL,
  runner_fingerprint TEXT NOT NULL, status TEXT NOT NULL, error_code TEXT NOT NULL DEFAULT '', output_sha TEXT,
  output_json TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '{}', reserve_pico INTEGER NOT NULL DEFAULT 0,
  late_result_sha TEXT NOT NULL DEFAULT '', started_at TEXT, finished_at TEXT);
CREATE TABLE IF NOT EXISTS ledger(
  seq INTEGER PRIMARY KEY AUTOINCREMENT, stage TEXT NOT NULL, attempt_id TEXT NOT NULL, kind TEXT NOT NULL,
  billing TEXT NOT NULL, delta_pico INTEGER, input_tokens INTEGER, output_tokens INTEGER, at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS attempt_task ON attempt(task_id);
CREATE INDEX IF NOT EXISTS ledger_attempt ON ledger(attempt_id);
`

// DB is an open run.db. All writes are single transactions; one handle uses one connection.
type DB struct {
	db     *sql.DB
	dir    string
	ro     bool
	lock   *os.File
	leased bool
}

func dsn(path string, ro bool) string {
	if ro {
		return "file:" + path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	}
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)&_txlock=immediate"
}

// Open creates a local-budget run.db or opens the same financial protocol.
// Legacy runs stay on their pinned binary; no automatic migration is performed.
func Open(runDir string) (*DB, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, "run directory")
	}
	path := filepath.Join(runDir, dbFile)
	fresh := true
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return nil, ident.Fail(ident.CodePathEscape, dbFile)
		}
		fresh = st.Size() == 0
		if !fresh {
			if err := checkProtocol(path); err != nil {
				return nil, err
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	if fresh {
		// An empty bootstrap may be retried, but never overwrite journaled state.
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
				return nil, errFinancialProtocol
			}
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	f.Close()
	sdb, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	sdb.SetMaxOpenConns(1)
	d := &DB{db: sdb, dir: runDir}
	if fresh {
		// Commit the version and schema to the main file before enabling WAL.
		// Immutable preflight must also recognize a new DB while another handle is live.
		err = d.tx(func(tx *sql.Tx) error {
			if _, e := tx.Exec(schemaSQL); e != nil {
				return e
			}
			_, e := tx.Exec(fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=%d", applicationID, schemaVersion))
			return e
		})
	}
	if err == nil {
		err = ensureQueryIndexes(sdb)
	}
	if err == nil {
		_, err = sdb.Exec("PRAGMA journal_mode=WAL")
	}
	if err != nil {
		sdb.Close()
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	return d, nil
}

// OpenReadOnly reads an existing run.db of the current financial protocol.
func OpenReadOnly(runDir string) (*DB, error) {
	path := filepath.Join(runDir, dbFile)
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	if err := checkProtocol(path); err != nil {
		return nil, err
	}
	sdb, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	sdb.SetMaxOpenConns(1)
	if err := sdb.Ping(); err != nil {
		sdb.Close()
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	return &DB{db: sdb, dir: runDir, ro: true}, nil
}

// Close releases the handle and any process lock.
func (d *DB) Close() error {
	if d.lock != nil {
		d.lock.Close()
		d.lock = nil
	}
	return d.db.Close()
}

func (d *DB) tx(fn func(*sql.Tx) error) error {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeFmt)
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeFmt, s)
	return t
}

// ---- runs ----

type specDoc struct {
	FinancialProtocol string
	Scope             string
	Kind              string
	PlanSHA           ident.SHA256
	StageCapPico      int64
	CallsCap          int
	Billing           Billing
	MaxAttempts       int
	Retry             []string
	Extra             string
}

func docOf(s RunSpec) specDoc {
	return specDoc{FinancialProtocol: FinancialProtocol, Scope: s.Scope, Kind: s.Kind, PlanSHA: s.PlanSHA, StageCapPico: s.StageCapPico, CallsCap: s.CallsCap,
		Billing: s.Billing, MaxAttempts: s.MaxAttempts, Retry: append([]string{}, s.Retry...), Extra: s.Extra}
}

func specOf(d specDoc) RunSpec {
	return RunSpec{Scope: d.Scope, Kind: d.Kind, PlanSHA: d.PlanSHA, StageCapPico: d.StageCapPico, CallsCap: d.CallsCap,
		Billing: d.Billing, MaxAttempts: d.MaxAttempts, Retry: d.Retry, Extra: d.Extra}
}

func randHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// EnsureRun creates the scope or verifies its stored identity byte for byte.
func (d *DB) EnsureRun(s RunSpec) (RunRow, error) { return d.ensureRun(s, false) }

// EnsureStandaloneRun is EnsureRun for a run directory that holds exactly one scope: in one
// transaction it accepts an empty run.db or one whose only run row is s.Scope (anything else is
// identity_drift and writes nothing), then ensures the row exactly as EnsureRun does.
func (d *DB) EnsureStandaloneRun(s RunSpec) (RunRow, error) { return d.ensureRun(s, true) }

func (d *DB) ensureRun(s RunSpec, standalone bool) (RunRow, error) {
	if s.Scope == "" || s.MaxAttempts < 1 || s.CallsCap < 1 || s.StageCapPico < 0 || (s.Billing != BillingMetered && s.Billing != BillingSubscription && s.Billing != BillingLocal) {
		return RunRow{}, ident.Fail(ident.CodeUsage, "run spec")
	}
	b, err := json.Marshal(docOf(s))
	if err != nil {
		return RunRow{}, err
	}
	err = d.tx(func(tx *sql.Tx) error {
		if standalone {
			rows, qe := tx.Query(`SELECT id FROM run`)
			if qe != nil {
				return qe
			}
			foreign := false
			for rows.Next() {
				var id string
				if qe = rows.Scan(&id); qe != nil {
					rows.Close()
					return qe
				}
				foreign = foreign || id != s.Scope
			}
			rows.Close()
			if qe = rows.Err(); qe != nil {
				return qe
			}
			if foreign {
				return ident.Fail(ident.CodeIdentityDrift, "run directory holds another scope than "+s.Scope)
			}
		}
		var have string
		switch e := tx.QueryRow(`SELECT identity_json FROM run WHERE id=?`, s.Scope).Scan(&have); {
		case e == sql.ErrNoRows:
			_, e = tx.Exec(`INSERT INTO run(id,kind,plan_sha,identity_json,instance_id) VALUES(?,?,?,?,?)`,
				s.Scope, s.Kind, string(s.PlanSHA), string(b), randHex())
			return e
		case e != nil:
			return e
		case have != string(b):
			return ident.Fail(ident.CodeIdentityDrift, "run "+s.Scope)
		}
		return nil
	})
	if err != nil {
		return RunRow{}, err
	}
	return d.Run(s.Scope)
}

// Run reads a scope.
func (d *DB) Run(scope string) (RunRow, error) {
	var r RunRow
	var idj string
	var owner sql.NullString
	err := d.db.QueryRow(`SELECT identity_json, instance_id, lease_owner FROM run WHERE id=?`, scope).Scan(&idj, &r.InstanceID, &owner)
	if err != nil {
		return r, ident.Fail(ident.CodeUnreadable, "run "+scope)
	}
	var sd specDoc
	if json.Unmarshal([]byte(idj), &sd) != nil {
		return r, ident.Fail(ident.CodeStrictJSON, "run identity")
	}
	if sd.FinancialProtocol != FinancialProtocol {
		return r, errFinancialProtocol
	}
	r.RunSpec, r.LeaseOwner = specOf(sd), owner.String
	return r, nil
}

// ---- tasks ----

// AddTasks registers planned tasks; re-adding an identical task is a no-op.
func (d *DB) AddTasks(specs []TaskSpec) error {
	return d.tx(func(tx *sql.Tx) error {
		for _, t := range specs {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM run WHERE id=?`, t.Scope).Scan(&n); err != nil || n == 0 {
				return ident.Fail(ident.CodeUsage, "task scope")
			}
			var kind, scope, cell, qid, req string
			switch e := tx.QueryRow(`SELECT kind,budget_scope,COALESCE(cell,''),qid_opaque,request_sha FROM task WHERE task_id=?`, t.TaskID).Scan(&kind, &scope, &cell, &qid, &req); {
			case e == sql.ErrNoRows:
				if t.State != StateUnrun && t.State != StateRetrievalFailed {
					return ident.Fail(ident.CodeUsage, "task state")
				}
				if _, e = tx.Exec(`INSERT INTO task(task_id,kind,budget_scope,cell,qid_opaque,request_sha,state) VALUES(?,?,?,?,?,?,?)`,
					t.TaskID, t.Kind, t.Scope, t.Cell, t.QID, string(t.RequestSHA), string(t.State)); e != nil {
					return e
				}
			case e != nil:
				return e
			case kind != t.Kind || scope != t.Scope || cell != t.Cell || qid != t.QID || req != string(t.RequestSHA):
				return ident.Fail(ident.CodeIdentityDrift, "task "+t.TaskID)
			}
		}
		return nil
	})
}

// Tasks lists the tasks of a scope in task-id order.
func (d *DB) Tasks(scope string) ([]TaskRow, error) {
	rows, err := d.db.Query(`SELECT task_id,kind,budget_scope,COALESCE(cell,''),qid_opaque,request_sha,state,claim_seq,COALESCE(selected_attempt_id,''),COALESCE(selected_output_sha,'')
		FROM task WHERE budget_scope=? ORDER BY task_id`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskRow
	for rows.Next() {
		var r TaskRow
		var req, st, sel string
		if err := rows.Scan(&r.TaskID, &r.Kind, &r.Scope, &r.Cell, &r.QID, &req, &st, &r.ClaimSeq, &r.SelectedAttemptID, &sel); err != nil {
			return nil, err
		}
		r.RequestSHA, r.State, r.SelectedOutputSHA = ident.SHA256(req), State(st), ident.SHA256(sel)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Attempts lists a task's attempts in order.
func (d *DB) Attempts(taskID string) ([]AttemptRow, error) {
	rows, err := d.db.Query(`SELECT id,task_id,n,claim_seq,runner_fingerprint,status,error_code,COALESCE(output_sha,''),output_json,usage_json,reserve_pico,late_result_sha,COALESCE(started_at,''),COALESCE(finished_at,'')
		FROM attempt WHERE task_id=? ORDER BY n`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AttemptRow
	for rows.Next() {
		var a AttemptRow
		var osha, late, uj, st, fin string
		if err := rows.Scan(&a.ID, &a.TaskID, &a.N, &a.ClaimSeq, &a.RunnerFP, &a.Status, &a.ErrorCode, &osha, &a.OutputJSON, &uj, &a.ReservePico, &late, &st, &fin); err != nil {
			return nil, err
		}
		a.OutputSHA, a.LateResultSHA, a.Started, a.Finished = ident.SHA256(osha), ident.SHA256(late), parseTime(st), parseTime(fin)
		_ = json.Unmarshal([]byte(uj), &a.Usage)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- admission ----

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// Exposure reports settled spend, unknown reserves and open reserves of a scope.
func (d *DB) Exposure(scope string) (Exposure, error) {
	return money.RunExposure(context.Background(), d.db, scope)
}

// Calls counts the dispatched (non-cancelled) attempts of a scope.
func (d *DB) Calls(scope string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!=?`, scope, StatusCancelled).Scan(&n)
	return n, err
}

// Admit grants one dispatch and reserves its cost in the same transaction.
func (d *DB) Admit(in AdmitIn) (Admission, error) {
	var adm Admission
	var blocked error
	err := d.tx(func(tx *sql.Tx) error {
		var err error
		adm, blocked, err = d.admitTx(tx, in, nil)
		return err
	})
	if err != nil {
		return Admission{}, err
	}
	if blocked != nil {
		return Admission{}, blocked
	}
	return adm, nil
}

// admissionBudget is transaction-local; QueueBatch reads scope totals once and
// advances them after each successful reservation. It is never a money cache.
type admissionBudget struct {
	scope    string
	calls    int
	exposure money.Exposure
}

// admitTx is the same admission path for synchronous and queued work. A budget
// refusal is returned separately so Admit can retain its historical blocked row;
// QueueBatch instead rolls the entire admission set back.
func (d *DB) admitTx(tx *sql.Tx, in AdmitIn, budget *admissionBudget) (Admission, error, error) {
	var adm Admission
	var blocked error
	err := func() error {
		var scope, st string
		var claim int64
		if err := tx.QueryRow(`SELECT budget_scope,state,claim_seq FROM task WHERE task_id=?`, in.TaskID).Scan(&scope, &st, &claim); err != nil {
			return ident.Fail(ident.CodeUsage, "task "+in.TaskID)
		}
		var idj string
		if err := tx.QueryRow(`SELECT identity_json FROM run WHERE id=?`, scope).Scan(&idj); err != nil {
			return ident.Fail(ident.CodeUsage, "run "+scope)
		}
		var sd specDoc
		if json.Unmarshal([]byte(idj), &sd) != nil {
			return ident.Fail(ident.CodeStrictJSON, "run identity")
		}
		var n int
		var lastCode string
		var dispatched int
		_ = tx.QueryRow(`SELECT COALESCE(MAX(n),0) FROM attempt WHERE task_id=?`, in.TaskID).Scan(&n)
		_ = tx.QueryRow(`SELECT COUNT(*) FROM attempt WHERE task_id=? AND status!=?`, in.TaskID, StatusCancelled).Scan(&dispatched)
		_ = tx.QueryRow(`SELECT COALESCE(error_code,'') FROM attempt WHERE task_id=? ORDER BY n DESC LIMIT 1`, in.TaskID).Scan(&lastCode)
		fresh := State(st) == StateUnrun || State(st) == StateBudgetBlocked
		switch State(st) {
		case StateUnrun, StateBudgetBlocked:
		case StateFailed, StateProtocolError:
			if dispatched >= sd.MaxAttempts || !contains(sd.Retry, lastCode) {
				return ErrNotDispatchable
			}
		default:
			return ErrNotDispatchable
		}
		if dispatched >= sd.MaxAttempts {
			return ErrNotDispatchable
		}
		reserve := in.ReservePico
		if sd.Billing != BillingMetered {
			reserve = 0
		}
		block := func(why string) error {
			if fresh {
				if _, err := tx.Exec(`UPDATE task SET state=? WHERE task_id=?`, string(StateBudgetBlocked), in.TaskID); err != nil {
					return err
				}
			}
			blocked = ident.Fail(ident.CodeBudget, why)
			return nil
		}
		var calls int
		if budget != nil {
			if budget.scope != scope {
				return ident.Fail(ident.CodeIdentityDrift, "batch budget scope")
			}
			calls = budget.calls
		} else if err := tx.QueryRow(`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!=?`, scope, StatusCancelled).Scan(&calls); err != nil {
			return err
		}
		if calls >= sd.CallsCap {
			return block("calls cap")
		}
		if sd.Billing == BillingMetered {
			var ex money.Exposure
			if budget != nil {
				ex = budget.exposure
			} else {
				var err error
				ex, err = money.RunExposure(context.Background(), tx, scope)
				if err != nil {
					return err
				}
			}
			if budget != nil {
				// Subtraction avoids overflowing a sum of many queued reserves.
				total := ex.Total()
				if total < 0 || total > sd.StageCapPico || reserve < 0 || reserve > sd.StageCapPico-total {
					return block("stage cap")
				}
			} else if !ex.Allows(reserve, sd.StageCapPico) {
				return block("stage cap")
			}
		}
		adm = Admission{AttemptID: fmt.Sprintf("%s/a%d", in.TaskID, n+1), N: n + 1, ClaimSeq: claim + 1}
		if _, err := tx.Exec(`INSERT INTO attempt(id,task_id,n,claim_seq,runner_fingerprint,status,reserve_pico,started_at) VALUES(?,?,?,?,?,?,?,?)`,
			adm.AttemptID, in.TaskID, adm.N, adm.ClaimSeq, in.RunnerFP, string(StateRunning), reserve, ts(in.Now)); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE task SET state=?, claim_seq=? WHERE task_id=?`, string(StateRunning), adm.ClaimSeq, in.TaskID); err != nil {
			return err
		}
		if err := money.ReserveRun(context.Background(), tx, scope, adm.AttemptID, sd.Billing, reserve, in.Now); err != nil {
			return err
		}
		if budget != nil {
			budget.calls++
			budget.exposure.OpenReservePico += reserve
		}
		return nil
	}()
	return adm, blocked, err
}

// Finish applies the outcome of an admitted attempt if the fence still matches.
func (d *DB) Finish(in FinishIn) (bool, error) {
	applied := false
	err := d.tx(func(tx *sql.Tx) error {
		var taskID, status string
		var claim, reserve int64
		if err := tx.QueryRow(`SELECT task_id,status,claim_seq,reserve_pico FROM attempt WHERE id=?`, in.AttemptID).Scan(&taskID, &status, &claim, &reserve); err != nil {
			return ident.Fail(ident.CodeUsage, "attempt "+in.AttemptID)
		}
		var taskClaim int64
		var scope string
		if err := tx.QueryRow(`SELECT claim_seq,budget_scope FROM task WHERE task_id=?`, taskID).Scan(&taskClaim, &scope); err != nil {
			return err
		}
		if status != string(StateRunning) || in.ClaimSeq != claim || taskClaim != claim {
			// a late result is evidence only: it never selects, never releases a reserve
			_, err := tx.Exec(`UPDATE attempt SET late_result_sha=? WHERE id=? AND late_result_sha=''`, string(in.OutputSHA), in.AttemptID)
			return err
		}
		var idj string
		if err := tx.QueryRow(`SELECT identity_json FROM run WHERE id=?`, scope).Scan(&idj); err != nil {
			return err
		}
		var sd specDoc
		if json.Unmarshal([]byte(idj), &sd) != nil {
			return ident.Fail(ident.CodeStrictJSON, "run identity")
		}
		var next State
		switch in.Status {
		case string(StateAccepted):
			next = StateAccepted
		case string(StateFailed):
			next = StateFailed
		case string(StateProtocolError):
			next = StateProtocolError
		case string(StateUnknown):
			next = StateUnknown
		case StatusCancelled:
			next = StateUnrun
		default:
			return ident.Fail(ident.CodeUsage, "finish status")
		}
		uj, _ := json.Marshal(in.Usage)
		if _, err := tx.Exec(`UPDATE attempt SET status=?, error_code=?, output_sha=?, output_json=?, usage_json=?, finished_at=? WHERE id=?`,
			in.Status, in.ErrorCode, nullStr(string(in.OutputSHA)), in.OutputJSON, string(uj), ts(in.Now), in.AttemptID); err != nil {
			return err
		}
		if next == StateAccepted {
			if _, err := tx.Exec(`UPDATE task SET state=?, selected_attempt_id=?, selected_output_sha=? WHERE task_id=?`, string(next), in.AttemptID, string(in.OutputSHA), taskID); err != nil {
				return err
			}
		} else if _, err := tx.Exec(`UPDATE task SET state=? WHERE task_id=?`, string(next), taskID); err != nil {
			return err
		}
		var cost *int64
		if in.CostKnown {
			cost = &in.CostPico
		}
		err := money.FinishRun(context.Background(), tx, scope, sd.Billing, money.Attempt{ID: in.AttemptID, ReservePico: reserve}, model.AttemptResult{AttemptID: in.AttemptID, Status: in.Status, Cost: cost, Usage: in.Usage}, in.Now)
		applied = err == nil
		return err
	})
	return applied, err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// RecoverRunning turns synchronous running attempts into unknown. Durable queued
// work belongs to the remote provider and keeps its reservation across restarts.
// Call only while holding the lease.
func (d *DB) RecoverRunning(now time.Time) (int, error) {
	n := 0
	err := d.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT a.id, a.task_id, t.budget_scope, r.identity_json FROM attempt a JOIN task t ON t.task_id=a.task_id JOIN run r ON r.id=t.budget_scope WHERE a.status='running' AND t.state!='queued'`)
		if err != nil {
			return err
		}
		type rec struct{ id, task, scope, idj string }
		var rs []rec
		for rows.Next() {
			var r rec
			if err := rows.Scan(&r.id, &r.task, &r.scope, &r.idj); err != nil {
				rows.Close()
				return err
			}
			rs = append(rs, r)
		}
		rows.Close()
		for _, r := range rs {
			var sd specDoc
			_ = json.Unmarshal([]byte(r.idj), &sd)
			if _, err := tx.Exec(`UPDATE attempt SET status=?, error_code=?, finished_at=? WHERE id=?`, string(StateUnknown), "unknown_outcome", ts(now), r.id); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE task SET state=? WHERE task_id=?`, string(StateUnknown), r.task); err != nil {
				return err
			}
			if err := money.UnknownRun(context.Background(), tx, r.scope, r.id, sd.Billing, now); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// Reconcile records the current protocol's operator decision in the work transaction.
func (d *DB) Reconcile(attemptID string, costPico int64, now time.Time) error {
	return d.tx(func(tx *sql.Tx) error {
		err := money.ReconcileRun(context.Background(), tx, attemptID, costPico, now)
		switch {
		case errors.Is(err, money.ErrRunAttemptMissing):
			return ident.Fail(ident.CodeUsage, "attempt")
		case errors.Is(err, money.ErrRunAttemptNotUnknown):
			return ident.Fail(ident.CodeUsage, "attempt is not an unreconciled unknown")
		default:
			return err
		}
	})
}

// ---- lease ----

// Lease takes the single-owner lease of a scope. Across handles and processes a flock on
// run.lock decides (it vanishes with a dead owner); on one handle the row's owner and expiry do.
func (d *DB) Lease(scope, owner string, ttl time.Duration, now time.Time) error {
	if d.ro {
		return ident.Fail(ident.CodeUsage, "read-only")
	}
	fresh := false
	if d.lock == nil {
		f, err := os.OpenFile(filepath.Join(d.dir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return ident.Fail(ident.CodeUnreadable, lockFile)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			return ErrLeaseHeld
		}
		d.lock, fresh = f, true
	}
	return d.tx(func(tx *sql.Tx) error {
		var cur sql.NullString
		var exp sql.NullString
		if err := tx.QueryRow(`SELECT lease_owner, lease_expires_at FROM run WHERE id=?`, scope).Scan(&cur, &exp); err != nil {
			return ident.Fail(ident.CodeUsage, "run "+scope)
		}
		if !fresh && cur.String != "" && cur.String != owner && parseTime(exp.String).After(now) {
			return ErrLeaseHeld
		}
		_, err := tx.Exec(`UPDATE run SET lease_owner=?, lease_expires_at=? WHERE id=?`, owner, ts(now.Add(ttl)), scope)
		d.leased = err == nil
		return err
	})
}

// Unlease clears the row lease of owner and releases the process lock.
func (d *DB) Unlease(scope, owner string) error {
	err := d.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE run SET lease_owner=NULL, lease_expires_at=NULL WHERE id=? AND lease_owner=?`, scope, owner)
		return err
	})
	if d.lock != nil {
		d.lock.Close()
		d.lock = nil
	}
	return err
}

// ---- ledger export ----

// ExportLedger writes the unchanged stage-ledger JSONL representation.
func (d *DB) ExportLedger(w io.Writer) error {
	return money.ExportRunLedger(context.Background(), d.db, w)
}
