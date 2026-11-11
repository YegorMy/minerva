package armdb_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"

	_ "modernc.org/sqlite"
)

// fakeStore implements armdb.FencedStore over a REAL rundb.DB (legacy methods) plus a
// second SQLite connection for the arm tables, with an in-test fence emulation: owner
// token, expiry and takeover. It stands in for Sol's rundb writer seam until it merges;
// the tests then switch to the real methods. The lease mutex is held for the whole
// fenced call, which emulates "fence check and commit in one transaction".
type fakeStore struct {
	db  *rundb.DB
	aux *sql.DB

	mu     sync.Mutex
	leases map[string]lease
	next   int
}

type lease struct {
	owner string
	exp   time.Time
}

var errLeaseHeld = errors.New("fake: lease held")

func newFakeStore(dir string) (*fakeStore, error) {
	db, err := rundb.Open(dir)
	if err != nil {
		return nil, err
	}
	aux, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "run.db")+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	aux.SetMaxOpenConns(1)
	return &fakeStore{db: db, aux: aux, leases: map[string]lease{}}, nil
}

func (s *fakeStore) close() { s.aux.Close(); s.db.Close() }

// acquire takes (or takes over, after expiry) the scope and returns a fresh opaque token.
func (s *fakeStore) acquire(scope string, ttl time.Duration, now time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.leases[scope]; ok && l.exp.After(now) {
		return "", errLeaseHeld
	}
	s.next++
	tok := fmt.Sprintf("tok-%d", s.next)
	s.leases[scope] = lease{owner: tok, exp: now.Add(ttl)}
	return tok, nil
}

// release simulates a clean process exit.
func (s *fakeStore) release(scope, tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leases[scope].owner == tok {
		delete(s.leases, scope)
	}
}

// check is the fence: current owner token, unexpired, matching scope.
func (s *fakeStore) check(f armdb.WriterFence, now time.Time) error {
	l, ok := s.leases[f.Scope]
	if f.Scope == "" || f.Owner == "" || !ok || l.owner != f.Owner || !l.exp.After(now) {
		return armdb.ErrLeaseLost
	}
	return nil
}

func (s *fakeStore) WriterTx(f armdb.WriterFence, now time.Time, fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(f, now); err != nil {
		return err
	}
	tx, err := s.aux.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *fakeStore) InitExtension(f armdb.WriterFence, now time.Time, name string, version int, ddl string) error {
	return s.WriterTx(f, now, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS evalkit_extension(name TEXT PRIMARY KEY, version INTEGER NOT NULL, ddl TEXT NOT NULL)`); err != nil {
			return err
		}
		var v int
		var d string
		switch err := tx.QueryRow(`SELECT version, ddl FROM evalkit_extension WHERE name=?`, name).Scan(&v, &d); {
		case err == sql.ErrNoRows:
			if _, err := tx.Exec(ddl); err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO evalkit_extension(name,version,ddl) VALUES(?,?,?)`, name, version, ddl)
			return err
		case err != nil:
			return err
		case v != version || d != ddl:
			return armdb.ErrExtensionMismatch
		}
		return nil
	})
}

func (s *fakeStore) ReadTx(fn func(*sql.Tx) error) error {
	tx, err := s.aux.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func (s *fakeStore) AddTasksFenced(f armdb.WriterFence, now time.Time, tasks []rundb.TaskSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(f, now); err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Scope != f.Scope {
			return fmt.Errorf("fake: task scope %q != fence scope %q", t.Scope, f.Scope)
		}
	}
	return s.db.AddTasks(tasks)
}

// inScope reports whether the task belongs to the fence scope.
func (s *fakeStore) inScope(scope, taskID string) bool {
	ts, err := s.db.Tasks(scope)
	if err != nil {
		return false
	}
	for _, t := range ts {
		if t.TaskID == taskID {
			return true
		}
	}
	return false
}

func (s *fakeStore) AdmitFenced(f armdb.WriterFence, in rundb.AdmitIn, expectedN int) (rundb.Admission, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(f, in.Now); err != nil {
		return rundb.Admission{}, err
	}
	if !s.inScope(f.Scope, in.TaskID) {
		return rundb.Admission{}, ident.Fail(ident.CodeUsage, "task outside the fence scope")
	}
	as, err := s.db.Attempts(in.TaskID)
	if err != nil {
		return rundb.Admission{}, err
	}
	if expectedN != len(as)+1 {
		return rundb.Admission{}, ident.Fail(ident.CodeIdentityDrift, "attempt ordinal")
	}
	return s.db.Admit(in)
}

func (s *fakeStore) FinishFenced(f armdb.WriterFence, in rundb.FinishIn) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(f, in.Now); err != nil {
		return false, err
	}
	found := false
	ts, _ := s.db.Tasks(f.Scope)
	for _, t := range ts {
		as, _ := s.db.Attempts(t.TaskID)
		for _, a := range as {
			found = found || a.ID == in.AttemptID
		}
	}
	if !found {
		return false, ident.Fail(ident.CodeUsage, "attempt outside the fence scope")
	}
	return s.db.Finish(in)
}

func (s *fakeStore) RecoverRunningFenced(f armdb.WriterFence, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(f, now); err != nil {
		return 0, err
	}
	// Scope-isolated recovery: only running attempts of fence.Scope become unknown (the
	// legacy RecoverRunning touches every scope, so it is not used here).
	n := 0
	ts, err := s.db.Tasks(f.Scope)
	if err != nil {
		return 0, err
	}
	for _, t := range ts {
		as, err := s.db.Attempts(t.TaskID)
		if err != nil {
			return n, err
		}
		for _, a := range as {
			if a.Status != string(rundb.StateRunning) {
				continue
			}
			if _, err := s.db.Finish(rundb.FinishIn{AttemptID: a.ID, ClaimSeq: a.ClaimSeq, Status: string(rundb.StateUnknown),
				ErrorCode: "unknown_outcome", Now: now}); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

func (s *fakeStore) Tasks(scope string) ([]rundb.TaskRow, error)    { return s.db.Tasks(scope) }
func (s *fakeStore) Attempts(id string) ([]rundb.AttemptRow, error) { return s.db.Attempts(id) }
func (s *fakeStore) Exposure(scope string) (rundb.Exposure, error)  { return s.db.Exposure(scope) }
func (s *fakeStore) Calls(scope string) (int, error)                { return s.db.Calls(scope) }

var _ armdb.FencedStore = (*fakeStore)(nil)
