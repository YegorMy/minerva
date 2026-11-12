package rundb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"aluna/minerva/experiments/evalkit/ident"

	_ "modernc.org/sqlite"
)

const (
	dbFile   = "run.db"
	lockFile = "run.lock"
	timeFmt  = time.RFC3339Nano
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS run(
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, plan_sha TEXT NOT NULL, allocation_id TEXT NOT NULL,
  allocation_state TEXT NOT NULL DEFAULT 'open', identity_json TEXT NOT NULL, instance_id TEXT NOT NULL,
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
CREATE TABLE IF NOT EXISTS alloc_binding(
  scope TEXT PRIMARY KEY REFERENCES run(id), allocation_id TEXT NOT NULL, stage TEXT NOT NULL, cap_pico INTEGER NOT NULL,
  calls_cap INTEGER NOT NULL, parent TEXT NOT NULL, run_db_id TEXT NOT NULL, root TEXT NOT NULL, instance TEXT NOT NULL);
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
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)&_txlock=immediate"
}

// Open opens (creating when absent, mode 0600) the run.db of runDir.
func Open(runDir string) (*DB, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, ident.Fail(ident.CodeUnreadable, "run directory")
	}
	path := filepath.Join(runDir, dbFile)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return nil, ident.Fail(ident.CodePathEscape, dbFile)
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
	if _, err := sdb.Exec(schemaSQL); err != nil {
		sdb.Close()
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
	}
	return &DB{db: sdb, dir: runDir}, nil
}

// OpenReadOnly opens an existing run.db for reading only.
func OpenReadOnly(runDir string) (*DB, error) {
	path := filepath.Join(runDir, dbFile)
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return nil, ident.Fail(ident.CodeUnreadable, dbFile)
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
	Scope        string
	Kind         string
	PlanSHA      ident.SHA256
	AllocationID string
	StageCapPico int64
	CallsCap     int
	Billing      Billing
	MaxAttempts  int
	Retry        []string
	Extra        string
	// Funding is stored only for the Anthropic ledger, so that the identity of every legacy
	// scope stays byte for byte what it was.
	Funding *ResolvedFunding `json:",omitempty"`
}

func docOf(s RunSpec) (specDoc, error) {
	r := append([]string{}, s.Retry...)
	d := specDoc{Scope: s.Scope, Kind: s.Kind, PlanSHA: s.PlanSHA, AllocationID: s.AllocationID, StageCapPico: s.StageCapPico, CallsCap: s.CallsCap,
		Billing: s.Billing, MaxAttempts: s.MaxAttempts, Retry: r, Extra: s.Extra}
	rf, err := s.Funding.Resolve()
	if err != nil {
		return d, ident.Fail(ident.CodeUsage, "run funding")
	}
	if rf.IsLedgerBound() {
		d.Funding = &rf
	}
	return d, nil
}

func specOf(d specDoc) RunSpec {
	s := RunSpec{Scope: d.Scope, Kind: d.Kind, PlanSHA: d.PlanSHA, AllocationID: d.AllocationID, StageCapPico: d.StageCapPico, CallsCap: d.CallsCap,
		Billing: d.Billing, MaxAttempts: d.MaxAttempts, Retry: d.Retry, Extra: d.Extra}
	if d.Funding != nil {
		s.Funding = Funding(*d.Funding)
	}
	return s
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
	doc, err := docOf(s)
	if err != nil {
		return RunRow{}, err
	}
	b, err := json.Marshal(doc)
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
			_, e = tx.Exec(`INSERT INTO run(id,kind,plan_sha,allocation_id,identity_json,instance_id) VALUES(?,?,?,?,?,?)`,
				s.Scope, s.Kind, string(s.PlanSHA), s.AllocationID, string(b), randHex())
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
	err := d.db.QueryRow(`SELECT identity_json, allocation_state, instance_id, lease_owner FROM run WHERE id=?`, scope).Scan(&idj, &r.AllocationState, &r.InstanceID, &owner)
	if err != nil {
		return r, ident.Fail(ident.CodeUnreadable, "run "+scope)
	}
	var sd specDoc
	if json.Unmarshal([]byte(idj), &sd) != nil {
		return r, ident.Fail(ident.CodeStrictJSON, "run identity")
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

func exposureTx(q interface {
	QueryRow(string, ...any) *sql.Row
}, scope string) (Exposure, error) {
	var total, unknown, open int64
	if err := q.QueryRow(`SELECT COALESCE(SUM(delta_pico),0) FROM ledger WHERE stage=? AND billing='metered'`, scope).Scan(&total); err != nil {
		return Exposure{}, err
	}
	if err := q.QueryRow(`SELECT COALESCE(SUM(a.reserve_pico),0) FROM attempt a JOIN task t ON t.task_id=a.task_id
		WHERE t.budget_scope=? AND a.status!='running'
		AND EXISTS(SELECT 1 FROM ledger l WHERE l.attempt_id=a.id AND l.kind='unknown')
		AND NOT EXISTS(SELECT 1 FROM ledger l WHERE l.attempt_id=a.id AND l.kind='reconcile')`, scope).Scan(&unknown); err != nil {
		return Exposure{}, err
	}
	if err := q.QueryRow(`SELECT COALESCE(SUM(a.reserve_pico),0) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status='running'`, scope).Scan(&open); err != nil {
		return Exposure{}, err
	}
	return Exposure{SettledPico: total - unknown - open, UnknownReservePico: unknown, OpenReservePico: open}, nil
}

// Exposure reports settled spend, unknown reserves and open reserves of a scope.
func (d *DB) Exposure(scope string) (Exposure, error) { return exposureTx(d.db, scope) }

// Calls counts the dispatched (non-cancelled) attempts of a scope.
func (d *DB) Calls(scope string) (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!=?`, scope, StatusCancelled).Scan(&n)
	return n, err
}

// allocBinding is what an Anthropic-funded scope recorded about its own allocation when it was
// sealed; the per-admission ledger guard compares the current ledger line with it.
type allocBinding struct {
	id, scope, stage, parent, dbID, root, instance string
	capPico                                        int64
	callsCap                                       int
}

// BindAllocation records the allocation of an Anthropic-funded scope (idempotent; any different
// binding for the scope is identity_drift). It is a no-op for legacy G3 funding. Call it before
// SealAllocation: admission refuses a scope that has no recorded binding.
func (d *DB) BindAllocation(a Allocation) error {
	rf, err := a.Funding.Resolve()
	if err != nil || a.ID() == "" {
		return ident.Fail(ident.CodeUsage, "allocation funding")
	}
	if !rf.IsLedgerBound() {
		return nil
	}
	want := allocBinding{id: a.ID(), scope: a.Scope, stage: a.Stage, parent: string(a.Binding.ParentPlanID), dbID: a.Binding.RunDBID, root: a.Binding.CanonicalRoot,
		instance: a.Binding.InstanceID, capPico: a.CapPico, callsCap: a.CallsCap}
	root, rerr := filepath.Abs(d.dir)
	if rerr == nil {
		root, rerr = filepath.EvalSymlinks(root)
	}
	if rerr != nil {
		return ident.Fail(ident.CodeUnreadable, "run directory")
	}
	return d.tx(func(tx *sql.Tx) error {
		// the binding must describe the run it funds: allocation id, money and calls terms,
		// parent plan, resolved funding, instance and this run directory, all taken from the run
		// itself; an incompatible bind returns here and leaves no row
		var idj, instance string
		if err := tx.QueryRow(`SELECT identity_json, instance_id FROM run WHERE id=?`, a.Scope).Scan(&idj, &instance); err != nil {
			return ident.Fail(ident.CodeUsage, "allocation scope")
		}
		var sd specDoc
		if json.Unmarshal([]byte(idj), &sd) != nil {
			return ident.Fail(ident.CodeStrictJSON, "run identity")
		}
		if sd.Funding == nil || *sd.Funding != rf || sd.AllocationID != want.id || sd.StageCapPico != a.CapPico || sd.CallsCap != a.CallsCap ||
			sd.PlanSHA != a.Binding.ParentPlanID || instance != a.Binding.InstanceID || root != a.Binding.CanonicalRoot {
			return ident.Fail(ident.CodeIdentityDrift, "allocation does not match the run it funds: "+a.Scope)
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO alloc_binding(scope,allocation_id,stage,cap_pico,calls_cap,parent,run_db_id,root,instance) VALUES(?,?,?,?,?,?,?,?,?)`,
			want.scope, want.id, want.stage, want.capPico, want.callsCap, want.parent, want.dbID, want.root, want.instance); err != nil {
			return ident.Fail(ident.CodeUsage, "allocation scope")
		}
		got, err := loadBinding(tx, want.scope)
		if err != nil || got == nil || *got != want {
			return ident.Fail(ident.CodeIdentityDrift, "allocation binding "+want.scope)
		}
		return nil
	})
}

func loadBinding(q interface {
	QueryRow(string, ...any) *sql.Row
}, scope string) (*allocBinding, error) {
	var b allocBinding
	err := q.QueryRow(`SELECT allocation_id,scope,stage,cap_pico,calls_cap,parent,run_db_id,root,instance FROM alloc_binding WHERE scope=?`, scope).
		Scan(&b.id, &b.scope, &b.stage, &b.capPico, &b.callsCap, &b.parent, &b.dbID, &b.root, &b.instance)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// funding reads the Anthropic funding recorded in the scope of a task (nil for legacy scopes).
func (d *DB) funding(taskID string) (*ResolvedFunding, string) {
	var idj, scope string
	if d.db.QueryRow(`SELECT r.identity_json, r.id FROM task t JOIN run r ON r.id=t.budget_scope WHERE t.task_id=?`, taskID).Scan(&idj, &scope) != nil {
		return nil, ""
	}
	var sd specDoc
	if json.Unmarshal([]byte(idj), &sd) != nil {
		return nil, ""
	}
	return sd.Funding, scope
}

// Admit grants one dispatch in a single immediate transaction. For an Anthropic-funded scope the
// whole admission also runs under the ledger lock and first checks the $100 ceiling against
// everything in that ledger, whoever wrote it.
func (d *DB) Admit(in AdmitIn) (Admission, error) {
	f, fscope := d.funding(in.TaskID)
	if f == nil {
		return d.admit(in, nil)
	}
	binding, berr := loadBinding(d.db, fscope) // read before the transaction: one connection per handle
	if berr != nil {
		return Admission{}, berr
	}
	var adm Admission
	root, rerr := filepath.Abs(d.dir)
	if rerr == nil {
		root, rerr = filepath.EvalSymlinks(root)
	}
	if rerr != nil {
		return Admission{}, ident.Fail(ident.CodeUnreadable, "run directory")
	}
	err := withLedgerLock(f.LedgerPath, func() error {
		var e error
		adm, e = d.admit(in, func(string) error { return ledgerGuard(*f, binding, root) })
		return e
	})
	if err != nil {
		return Admission{}, err
	}
	return adm, nil
}

// admit is Admit; pre, when set, runs inside the transaction after the allocation check and
// refuses with a budget error (the task becomes budget_blocked) or fails closed with its own.
func (d *DB) admit(in AdmitIn, pre func(scope string) error) (Admission, error) {
	var adm Admission
	var blocked error
	err := d.tx(func(tx *sql.Tx) error {
		var scope, st string
		var claim int64
		if err := tx.QueryRow(`SELECT budget_scope,state,claim_seq FROM task WHERE task_id=?`, in.TaskID).Scan(&scope, &st, &claim); err != nil {
			return ident.Fail(ident.CodeUsage, "task "+in.TaskID)
		}
		var idj, alloc string
		if err := tx.QueryRow(`SELECT identity_json, allocation_state FROM run WHERE id=?`, scope).Scan(&idj, &alloc); err != nil {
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
		if alloc != AllocOpen {
			return block("allocation closed")
		}
		if pre != nil {
			if perr := pre(scope); ident.CodeOf(perr) == ident.CodeBudget {
				return block("ledger")
			} else if perr != nil {
				return perr
			}
		}
		var calls int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=? AND a.status!=?`, scope, StatusCancelled).Scan(&calls); err != nil {
			return err
		}
		if calls >= sd.CallsCap {
			return block("calls cap")
		}
		if sd.Billing == BillingMetered {
			ex, err := exposureTx(tx, scope)
			if err != nil {
				return err
			}
			if reserve < 0 || ex.Total()+reserve > sd.StageCapPico {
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
		var delta any
		if sd.Billing == BillingMetered {
			delta = reserve
		}
		_, err := tx.Exec(`INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,at) VALUES(?,?,?,?,?,?)`, scope, adm.AttemptID, KindReserve, string(sd.Billing), delta, ts(in.Now))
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

func ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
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
		kind, delta := KindSettle, any(nil)
		switch {
		case in.Status == StatusCancelled:
			if sd.Billing == BillingMetered {
				delta = -reserve
			}
		case in.Status == string(StateUnknown) || (sd.Billing == BillingMetered && !in.CostKnown):
			kind = KindUnknown
			if sd.Billing == BillingMetered {
				delta = int64(0)
			}
		case sd.Billing == BillingMetered:
			delta = in.CostPico - reserve
		}
		_, err := tx.Exec(`INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,input_tokens,output_tokens,at) VALUES(?,?,?,?,?,?,?,?)`,
			scope, in.AttemptID, kind, string(sd.Billing), delta, ptr(in.Usage.InputTokens), ptr(in.Usage.OutputTokens), ts(in.Now))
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

// RecoverRunning turns every running attempt into unknown. Call it only while holding the lease.
func (d *DB) RecoverRunning(now time.Time) (int, error) {
	n := 0
	err := d.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT a.id, a.task_id, t.budget_scope, r.identity_json FROM attempt a JOIN task t ON t.task_id=a.task_id JOIN run r ON r.id=t.budget_scope WHERE a.status='running'`)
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
			var delta any
			if sd.Billing == BillingMetered {
				delta = int64(0)
			}
			if _, err := tx.Exec(`INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,at) VALUES(?,?,?,?,?,?)`, r.scope, r.id, KindUnknown, string(sd.Billing), delta, ts(now)); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// Reconcile proves the cost of an unknown attempt and settles its reserve. It is allowed after
// the allocation is closed.
func (d *DB) Reconcile(attemptID string, costPico int64, now time.Time) error {
	return d.tx(func(tx *sql.Tx) error {
		var reserve int64
		var scope, billing string
		if err := tx.QueryRow(`SELECT a.reserve_pico, t.budget_scope, (SELECT billing FROM ledger WHERE attempt_id=a.id LIMIT 1) FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE a.id=?`, attemptID).Scan(&reserve, &scope, &billing); err != nil {
			return ident.Fail(ident.CodeUsage, "attempt")
		}
		var unk, rec int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind='unknown'`, attemptID).Scan(&unk)
		_ = tx.QueryRow(`SELECT COUNT(*) FROM ledger WHERE attempt_id=? AND kind='reconcile'`, attemptID).Scan(&rec)
		if unk == 0 || rec > 0 || costPico < 0 {
			return ident.Fail(ident.CodeUsage, "attempt is not an unreconciled unknown")
		}
		var delta any
		if billing == string(BillingMetered) {
			delta = costPico - reserve
		}
		_, err := tx.Exec(`INSERT INTO ledger(stage,attempt_id,kind,billing,delta_pico,at) VALUES(?,?,?,?,?,?)`, scope, attemptID, KindReconcile, billing, delta, ts(now))
		return err
	})
}

// Settle closes the allocation of a scope and reports what it releases; it is idempotent.
func (d *DB) Settle(scope string, now time.Time) (SettleResult, error) {
	var res SettleResult
	err := d.tx(func(tx *sql.Tx) error {
		var alloc, state, idj string
		if err := tx.QueryRow(`SELECT allocation_id, allocation_state, identity_json FROM run WHERE id=?`, scope).Scan(&alloc, &state, &idj); err != nil {
			return ident.Fail(ident.CodeUsage, "run "+scope)
		}
		var sd specDoc
		_ = json.Unmarshal([]byte(idj), &sd)
		if state == AllocOpen {
			if _, err := tx.Exec(`UPDATE run SET allocation_state=? WHERE id=?`, AllocClosed, scope); err != nil {
				return err
			}
			res.Newly = true
		}
		ex, err := exposureTx(tx, scope)
		if err != nil {
			return err
		}
		res.AllocationID, res.Exposure = alloc, ex
		if sd.Funding != nil {
			res.Funding = *sd.Funding
		}
		if sd.Billing == BillingMetered {
			res.ReleasedPico = sd.StageCapPico - ex.Total()
			if res.ReleasedPico < 0 {
				res.ReleasedPico = 0
			}
		}
		return nil
	})
	return res, err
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

// ExportLedger writes the stage ledger as JSONL, one row per line, in sequence order.
func (d *DB) ExportLedger(w io.Writer) error {
	rows, err := d.db.Query(`SELECT seq,stage,attempt_id,kind,billing,delta_pico,input_tokens,output_tokens,at FROM ledger ORDER BY seq`)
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
