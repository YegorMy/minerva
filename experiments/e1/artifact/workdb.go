package artifact

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/runner"
	_ "modernc.org/sqlite"
)

// FinancialProtocol identifies E1 attempts and money committed in one database.
const FinancialProtocol = "e1-local-budget/1"
const WorkDBName = "work.db"
const workApplicationID = 0x4d564531 // MVE1

var ErrFinancialProtocol = errors.New("e1 financial protocol: use a new run directory or the pinned legacy binary")

const workSchema = `
CREATE TABLE policy(identity_json TEXT NOT NULL);
CREATE TABLE task(task_id TEXT PRIMARY KEY,budget_scope TEXT NOT NULL);
CREATE TABLE attempt(id TEXT PRIMARY KEY,task_id TEXT NOT NULL REFERENCES task(task_id),status TEXT NOT NULL,reserve_pico INTEGER NOT NULL,usage_json TEXT,accounting_json BLOB,cli_equiv INTEGER,no_call INTEGER NOT NULL DEFAULT 0,breach INTEGER NOT NULL DEFAULT 0);
CREATE TABLE ledger(seq INTEGER PRIMARY KEY AUTOINCREMENT,stage TEXT NOT NULL,attempt_id TEXT NOT NULL REFERENCES attempt(id),kind TEXT NOT NULL,billing TEXT NOT NULL,delta_pico INTEGER,input_tokens INTEGER,output_tokens INTEGER,at TEXT NOT NULL);
CREATE TABLE event(seq INTEGER PRIMARY KEY AUTOINCREMENT,attempt_id TEXT NOT NULL REFERENCES attempt(id),kind TEXT NOT NULL,body BLOB NOT NULL,UNIQUE(attempt_id,kind));
`

// WorkBudget pins one run's local financial policy. CallsCap zero is unbounded,
// as in the historical E1 subscription policy; the task attempt limit still applies.
type WorkBudget struct {
	Protocol, RunID, Stage, PriceTable string
	Billing                            money.Billing
	Cap                                Money
	CallsCap                           int
}

// WorkDB is the work journal shared by E1 extraction and answer execution.
// Paid attempts and their accounting always commit together.
type WorkDB struct {
	db     *sql.DB
	budget WorkBudget
	lock   *os.File
}

// CheckWorkDirectory refuses legacy journals before descriptors or credentials change.
func CheckWorkDirectory(dir string) error {
	for _, name := range []string{RunName, "ANSWER-RUN.json"} {
		raw, e := ReadFileLimited(filepath.Join(dir, name), 64<<20)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		var header struct {
			Protocol string `json:"financial_protocol"`
		}
		if json.Unmarshal(raw, &header) != nil || header.Protocol != FinancialProtocol {
			return ErrFinancialProtocol
		}
	}

	for _, name := range []string{JournalName, "answer-journal.jsonl"} {
		if _, e := os.Lstat(filepath.Join(dir, name)); e == nil {
			return ErrFinancialProtocol
		} else if !os.IsNotExist(e) {
			return e
		}
	}
	path := filepath.Join(dir, WorkDBName)
	if st, e := os.Lstat(path); e == nil {
		if !st.Mode().IsRegular() {
			return ErrFinancialProtocol
		}
		if st.Size() > 0 {
			return checkWorkHeader(path)
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, e := os.Lstat(path + suffix); !os.IsNotExist(e) {
				return ErrFinancialProtocol
			}
		}
	} else if !os.IsNotExist(e) {
		return e
	}

	return nil
}

func checkWorkHeader(path string) error {
	d, e := sql.Open("sqlite", "file:"+path+"?mode=ro&immutable=1")
	if e != nil {
		return ErrFinancialProtocol
	}
	defer d.Close()
	var app, version int
	if d.QueryRow("PRAGMA application_id").Scan(&app) != nil || d.QueryRow("PRAGMA user_version").Scan(&version) != nil || app != workApplicationID || version != 1 {
		return ErrFinancialProtocol
	}
	return nil
}

// OpenWorkDB opens only the current protocol; old JSONL remains read-only history.
func OpenWorkDB(dir string, b WorkBudget) (*WorkDB, error) {
	if b.Protocol != FinancialProtocol || b.RunID == "" || b.Stage == "" || b.PriceTable == "" || b.Cap < 0 || b.CallsCap < 0 || (b.Billing != money.BillingMetered && b.Billing != money.BillingSubscription) {
		return nil, ErrFinancialProtocol
	}
	if e := CheckWorkDirectory(dir); e != nil {
		return nil, e
	}
	path := filepath.Join(dir, WorkDBName)
	fresh := true
	if st, e := os.Lstat(path); e == nil {
		if !st.Mode().IsRegular() {
			return nil, ErrFinancialProtocol
		}
		fresh = st.Size() == 0
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	if fresh {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, e := os.Lstat(path + suffix); !os.IsNotExist(e) {
				return nil, ErrFinancialProtocol
			}
		}
	}
	if e := os.MkdirAll(dir, DirMode); e != nil {
		return nil, e
	}
	lock, e := os.OpenFile(filepath.Join(dir, "work.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, FileMode)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		lock.Close()
		return nil, e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, FileMode)
	if e != nil {
		lock.Close()
		return nil, e
	}
	f.Close()
	db, e := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)&_txlock=immediate")
	if e != nil {
		lock.Close()
		return nil, e
	}
	db.SetMaxOpenConns(1)
	d := &WorkDB{db: db, budget: b, lock: lock}
	raw, e := Marshal(b)
	if e == nil {
		e = d.tx(func(tx *sql.Tx) error {
			if fresh {
				if _, e := tx.Exec(workSchema); e != nil {
					return e
				}
				if _, e := tx.Exec(fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=1", workApplicationID)); e != nil {
					return e
				}
				_, e := tx.Exec("INSERT INTO policy(identity_json) VALUES(?)", raw)
				return e
			}
			var old []byte
			if e := tx.QueryRow("SELECT identity_json FROM policy").Scan(&old); e != nil {
				return e
			}
			if !bytes.Equal(old, raw) {
				return fmt.Errorf("%w: local budget identity differs", ErrFormat)
			}
			return nil
		})
	}
	if e == nil {
		_, e = db.Exec("PRAGMA journal_mode=WAL")
	}
	if e != nil {
		d.Close()
		return nil, e
	}
	return d, nil
}

func (d *WorkDB) Close() error {
	e := d.db.Close()
	if d.lock != nil {
		if le := d.lock.Close(); e == nil {
			e = le
		}
	}
	return e
}
func (d *WorkDB) tx(fn func(*sql.Tx) error) error {
	tx, e := d.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = fn(tx); e != nil {
		return e
	}
	return tx.Commit()
}

// Start commits the work's started row and its reservation before dispatch.
func (d *WorkDB) Start(taskID, attemptID string, reserve Money, started any) error {
	if taskID == "" || attemptID == "" || reserve < 0 {
		return fmt.Errorf("%w: bad work reservation", ErrFormat)
	}
	body, e := JSONLine(started)
	if e != nil {
		return e
	}
	return d.tx(func(tx *sql.Tx) error {
		var breaches int
		if e := tx.QueryRow("SELECT count(*) FROM attempt WHERE breach=1").Scan(&breaches); e != nil {
			return e
		}
		if breaches > 0 {
			return ErrBoundBreach
		}
		if d.budget.Billing == money.BillingSubscription {
			reserve = 0
			var calls int
			if e := tx.QueryRow("SELECT count(*) FROM attempt").Scan(&calls); e != nil {
				return e
			}
			if d.budget.CallsCap > 0 && calls >= d.budget.CallsCap {
				return ErrCallCap
			}
		} else {
			ex, e := money.RunExposure(context.Background(), tx, d.budget.Stage)
			if e != nil {
				return e
			}
			if e = CheckCeiling(Totals{Settled: Money(ex.SettledPico), Open: Money(ex.OpenReservePico + ex.UnknownReservePico)}, reserve, d.budget.Cap); e != nil {
				return e
			}
		}
		if _, e := tx.Exec("INSERT OR IGNORE INTO task(task_id,budget_scope) VALUES(?,?)", taskID, d.budget.Stage); e != nil {
			return e
		}
		if _, e := tx.Exec("INSERT INTO attempt(id,task_id,status,reserve_pico) VALUES(?,?,'running',?)", attemptID, taskID, int64(reserve)); e != nil {
			return e
		}
		if _, e := tx.Exec("INSERT INTO event(attempt_id,kind,body) VALUES(?,'start',?)", attemptID, body); e != nil {
			return e
		}
		return money.ReserveRun(context.Background(), tx, d.budget.Stage, attemptID, d.budget.Billing, int64(reserve), time.Now())
	})
}

// WorkCost distinguishes unknown money from a proven zero-provider outcome.
// CLIEquivalent is informational subscription usage, never charged USD.
type WorkCost struct {
	Known         *Money
	NoCall        bool
	Usage         runner.Usage
	CLIEquivalent *Money
}

// Finish commits the terminal work row and accounting together. A known cost above
// its bound is committed truthfully, then stops future admission with ErrBoundBreach.
func (d *WorkDB) Finish(attemptID string, finished any, c WorkCost) error {
	body, e := JSONLine(finished)
	if e != nil {
		return e
	}
	accounting, e := Marshal(c)
	if e != nil {
		return e
	}
	breach := false
	e = d.tx(func(tx *sql.Tx) error {
		var old, oldAccounting []byte
		if e := tx.QueryRow("SELECT e.body,a.accounting_json FROM event e JOIN attempt a ON a.id=e.attempt_id WHERE e.attempt_id=? AND e.kind='finish'", attemptID).Scan(&old, &oldAccounting); e == nil {
			if !bytes.Equal(old, body) || !bytes.Equal(oldAccounting, accounting) {
				return fmt.Errorf("%w: conflicting terminal work row", ErrFormat)
			}
			var n int
			e = tx.QueryRow("SELECT breach FROM attempt WHERE id=?", attemptID).Scan(&n)
			breach = n != 0
			return e
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var reserve int64
		if e := tx.QueryRow("SELECT reserve_pico FROM attempt WHERE id=? AND status='running'", attemptID).Scan(&reserve); e != nil {
			return e
		}
		status := "accepted"
		var cost *int64
		if c.NoCall {
			zero := int64(0)
			cost = &zero
		} else if c.Known != nil {
			v := int64(*c.Known)
			if v < 0 {
				return fmt.Errorf("%w: negative cost", ErrFormat)
			}
			cost = &v
		}
		if cost == nil && d.budget.Billing == money.BillingMetered {
			status = "unknown"
		}
		if cost != nil && d.budget.Billing == money.BillingMetered {
			breach = *cost > reserve
		}
		usage, e := json.Marshal(c.Usage)
		if e != nil {
			return e
		}
		var equiv any
		if c.CLIEquivalent != nil {
			equiv = int64(*c.CLIEquivalent)
		}
		if _, e = tx.Exec("UPDATE attempt SET status='finished',usage_json=?,accounting_json=?,cli_equiv=?,no_call=?,breach=? WHERE id=?", usage, accounting, equiv, c.NoCall, breach, attemptID); e != nil {
			return e
		}
		if _, e = tx.Exec("INSERT INTO event(attempt_id,kind,body) VALUES(?,'finish',?)", attemptID, body); e != nil {
			return e
		}
		return money.FinishRun(context.Background(), tx, d.budget.Stage, d.budget.Billing, money.Attempt{ID: attemptID, ReservePico: reserve}, model.AttemptResult{Status: status, Cost: cost, Usage: c.Usage}, time.Now())
	})
	if e == nil && breach {
		return ErrBoundBreach
	}
	return e
}

// ReadWorkRows reads committed work only. The bool distinguishes a current DB
// from an absent DB, so callers never silently fall back after a DB error.
func ReadWorkRows(dir string, maxBytes int64) ([]byte, bool, error) {
	path := filepath.Join(dir, WorkDBName)
	if _, e := os.Lstat(path); os.IsNotExist(e) {
		for _, name := range []string{RunName, "ANSWER-RUN.json"} {
			raw, err := ReadFileLimited(filepath.Join(dir, name), 64<<20)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, true, err
			}
			var h struct {
				Protocol string `json:"financial_protocol"`
			}
			if json.Unmarshal(raw, &h) != nil {
				return nil, true, ErrFormat
			}
			if h.Protocol != "" {
				return nil, true, ErrFinancialProtocol
			}
		}
		return nil, false, nil
	} else if e != nil {
		return nil, true, e
	}
	d, _, e := readWorkDB(dir)
	if e != nil {
		return nil, true, e
	}
	defer d.Close()
	var total int64
	if e = d.QueryRow("SELECT COALESCE(sum(length(body)),0) FROM event").Scan(&total); e != nil {
		return nil, true, e
	}
	if total > maxBytes {
		return nil, true, ErrTooLarge
	}
	rows, e := d.Query("SELECT body FROM event ORDER BY seq")
	if e != nil {
		return nil, true, e
	}
	defer rows.Close()
	var out bytes.Buffer
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, true, e
		}
		if int64(out.Len())+int64(len(b)) > maxBytes {
			return nil, true, ErrTooLarge
		}
		out.Write(b)
	}
	return out.Bytes(), true, rows.Err()
}

var workCLIUSD = regexp.MustCompile(`cli_reported_usd_equivalent=([0-9]+(?:\.[0-9]+)?)`)

// WorkAccounting preserves E1 certainty and informational CLI-equivalent usage.
func WorkAccounting(c CostRecord, r runner.Result, subscription bool) WorkCost {
	out := WorkCost{Usage: r.Usage}
	if subscription {
		if m := workCLIUSD.FindStringSubmatch(r.Diagnostics.Detail); m != nil {
			if v, e := ParseMoney(m[1]); e == nil {
				out.CLIEquivalent = &v
			}
		}
		return out
	}
	out.NoCall = r.Usage.ProviderRequests != nil && *r.Usage.ProviderRequests == 0
	if v, ok := c.Known(); ok {
		out.Known = &v
	}
	return out
}

// WorkTotals is a read-only local view. Unpriced calls have no USD exposure.
type WorkTotals struct {
	Billing                              money.Billing   `json:"billing"`
	Exposure                             *money.Exposure `json:"exposure"`
	OpenCount, SettledCount, BreachCount int
	BreachExcess                         Money
	Subscription                         SubTotals
}

func readWorkDB(dir string) (*sql.DB, WorkBudget, error) {
	var b WorkBudget
	if e := CheckWorkDirectory(dir); e != nil {
		return nil, b, e
	}
	path := filepath.Join(dir, WorkDBName)
	if st, e := os.Lstat(path); e != nil {
		return nil, b, e
	} else if !st.Mode().IsRegular() {
		return nil, b, ErrFinancialProtocol
	}
	// A closed/checkpointed run has no WAL. Immutable avoids creating sidecars on
	// an offline read; a live WAL must use SQLite's ordinary read-only snapshot.
	uri := "file:" + path + "?mode=ro&_pragma=query_only(1)"
	if _, e := os.Lstat(path + "-wal"); os.IsNotExist(e) {
		uri += "&immutable=1"
	}
	d, e := sql.Open("sqlite", uri)
	if e != nil {
		return nil, b, e
	}
	var raw []byte
	e = d.QueryRow("SELECT identity_json FROM policy").Scan(&raw)
	if e == nil {
		e = json.Unmarshal(raw, &b)
	}
	if e != nil || b.Protocol != FinancialProtocol {
		d.Close()
		return nil, b, ErrFinancialProtocol
	}
	return d, b, nil
}

// ReadWorkTotals never admits, repairs or transfers spend to another ledger.
func ReadWorkTotals(dir string) (*WorkTotals, error) {
	d, b, e := readWorkDB(dir)
	if e != nil {
		return nil, e
	}
	defer d.Close()
	out := &WorkTotals{Billing: b.Billing}
	if b.Billing == money.BillingMetered {
		ex, e := money.RunExposure(context.Background(), d, b.Stage)
		if e != nil {
			return nil, e
		}
		out.Exposure = &ex
	}
	costs, e := money.RunAttemptCosts(context.Background(), d, b.Stage)
	if e != nil {
		return nil, e
	}
	rows, e := d.Query("SELECT id,status,usage_json,cli_equiv,no_call,breach FROM attempt")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		var raw []byte
		var eq sql.NullInt64
		var noCall, breach bool
		if e = rows.Scan(&id, &status, &raw, &eq, &noCall, &breach); e != nil {
			return nil, e
		}
		if b.Billing == money.BillingSubscription {
			u := runner.Usage{}
			if len(raw) > 0 && json.Unmarshal(raw, &u) != nil {
				return nil, ErrFormat
			}
			s := &out.Subscription
			s.Calls++
			if u.InputTokens == nil || u.OutputTokens == nil || *u.InputTokens < 0 || *u.OutputTokens < 0 {
				s.TokenUnknownCalls++
			} else {
				s.InputTokens += *u.InputTokens
				s.OutputTokens += *u.OutputTokens
			}
			if eq.Valid {
				s.CLIEquivalentKnown += Money(eq.Int64)
			} else {
				s.CLIEquivalentUnknownCalls++
			}
			continue
		}
		c := costs[id]
		if status == "running" || c.UnknownHeld {
			out.OpenCount++
		} else if c.Known && !noCall {
			out.SettledCount++
		}
		if breach {
			out.BreachCount++
			out.BreachExcess += Money(c.CostPico - c.ReservePico)
		}
	}
	return out, rows.Err()
}
