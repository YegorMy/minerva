package sqlite

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"golang.org/x/sys/unix"
)

// ReadStore is a read-only handle for `extract status` (RFC-014 P2.4a §3.4). It never takes the
// data-directory lock, never creates a directory or file, never migrates, never runs
// RecoverExpired and never replays the deletion journal: it only reads one consistent snapshot.
type ReadStore struct {
	db      *sql.DB
	root    string
	blobs   app.BlobStore
	gate    policy.Gate
	version int
	st      *Store // read-only wrapper over db: only its *Tx read helpers are used
}

// OpenReadOnly opens an existing database read-only (mode=ro, query_only). A schema version
// other than the current one is refused with model.ErrInvalid: an older one names the write
// command that migrates it, a newer one asks for a newer binary.
func OpenReadOnly(ctx context.Context, root string, blobs app.BlobStore, gates ...policy.Gate) (*ReadStore, error) {
	return openReadOnly(ctx, root, blobs, false, gates...)
}

// OpenContentReadOnly pins an idle, checkpointed store under a shared existing
// writer lock. Immutable SQLite reads prevent creation of WAL/SHM sidecars. A live
// writer or unreconciled WAL is refused rather than silently reading stale data.
func OpenContentReadOnly(ctx context.Context, root string, blobs app.BlobStore, gates ...policy.Gate) (*ReadStore, error) {
	path := filepath.Join(root, ".lock")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return nil, model.ErrInvalid
	}
	lock, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("close the store writer before reading content: %w: %w", model.ErrConflict, err)
	}
	s, err := openReadOnly(ctx, root, blobs, true, gates...)
	if err != nil {
		unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		lock.Close()
		return nil, err
	}
	s.st.lock = lock
	return s, nil
}

func openReadOnly(ctx context.Context, root string, blobs app.BlobStore, immutable bool, gates ...policy.Gate) (*ReadStore, error) {
	if len(gates) > 1 {
		return nil, fmt.Errorf("at most one policy gate is supported: %w", model.ErrInvalid)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if info, e := os.Lstat(root); e != nil {
		return nil, fmt.Errorf("no Minerva data directory at the given path: %w", model.ErrInvalid)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("data directory must not be a symlink: %w", model.ErrInvalid)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("data directory is not a directory: %w", model.ErrInvalid)
	}
	path := filepath.Join(root, "minerva.db")
	if info, e := os.Lstat(path); e != nil {
		return nil, fmt.Errorf("no Minerva database in the data directory: %w", model.ErrInvalid)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database must be a regular file: %w", model.ErrInvalid)
	}
	u := url.URL{Scheme: "file", Path: path}
	query := "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	if immutable {
		for _, suffix := range []string{"-wal", "-journal"} {
			info, err := os.Stat(path + suffix)
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			if err == nil && info.Size() != 0 {
				return nil, fmt.Errorf("checkpoint or recover the store before reading content: %w", model.ErrConflict)
			}
		}
		query += "&immutable=1"
	}
	db, err := sql.Open("sqlite", u.String()+query)
	if err != nil {
		return nil, err
	}
	s := &ReadStore{db: db, root: root, blobs: blobs}
	if len(gates) == 1 {
		s.gate = gates[0]
	}
	s.st = &Store{db: db, root: root, blobs: blobs, gate: s.gate}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*ReadStore, error) { db.Close(); return nil, err }
	if err := db.PingContext(ctx); err != nil {
		return fail(fmt.Errorf("cannot open the database read-only: %w", model.ErrInvalid))
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&s.version); err != nil {
		return fail(err)
	}
	switch {
	case s.version < migrations.Version:
		return fail(fmt.Errorf("database schema version %d is older than %d and status never migrates; run a write command first (for example `minerva extract resume`) to upgrade it: %w",
			s.version, migrations.Version, model.ErrInvalid))
	case s.version > migrations.Version:
		return fail(fmt.Errorf("database schema version %d is newer than this minerva supports (%d); use a newer minerva: %w", s.version, migrations.Version, model.ErrInvalid))
	}
	return s, nil
}

// SpaceLedgerTotals is Store.SpaceLedgerTotals over the read-only connection.
func (s *ReadStore) SpaceLedgerTotals(ctx context.Context, auth model.Auth, space string) (model.LedgerTotals, error) {
	return s.st.SpaceLedgerTotals(ctx, auth, space)
}

func (s *ReadStore) LedgerTotalsInSpace(ctx context.Context, auth model.Auth, space, ledgerID string) (model.LedgerTotals, error) {
	return s.st.LedgerTotalsInSpace(ctx, auth, space, ledgerID)
}

// SchemaVersion is the user_version seen at open.
func (s *ReadStore) SchemaVersion() int { return s.version }

// ContentStore exposes canonical queries over the read-only connection only after
// every journaled deletion has reached the DB. Status can inspect an unreconciled
// store, but content reads must not resurrect a deletion recorded before a crash.
// The caller owns the returned Store and closes it instead of this ReadStore.
func (s *ReadStore) ContentStore(ctx context.Context) (*Store, error) {
	f, err := os.Open(filepath.Join(s.root, "deletions.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("cannot verify deletion policy; open the store for recovery: %w", model.ErrInvalid)
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		var e deletionEntry
		if json.Unmarshal(scan.Bytes(), &e) != nil || e.ArtifactID == "" || e.SpaceID == "" {
			return nil, fmt.Errorf("invalid deletion policy: %w", model.ErrInvalid)
		}
		for _, id := range append([]string{e.ArtifactID}, e.Artifacts...) {
			var n int
			if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM tombstones WHERE kind='artifact' AND id=?", id).Scan(&n); err != nil {
				return nil, err
			}
			if n != 1 {
				return nil, fmt.Errorf("pending deletion policy; open the store for recovery: %w", model.ErrInvalid)
			}
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	return s.st, nil
}

// ContentRuntime enables vector RAM only on an immutable content reader holding
// the shared writer lock. Status readers and writable Stores cannot enable it.
func (s *ReadStore) ContentRuntime(ctx context.Context) (*Store, error) {
	if s.st.lock == nil {
		return nil, model.ErrDenied
	}
	repo, err := s.ContentStore(ctx)
	if err != nil {
		return nil, err
	}
	repo.vectorRAM = &vectorRAM{}
	return repo, nil
}

// ReadTx runs fn inside ONE read transaction: every read of fn sees the same snapshot.
func (s *ReadStore) ReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// Close releases the handle.
func (s *ReadStore) Close() error { return s.st.Close() }
