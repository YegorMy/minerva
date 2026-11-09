package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"aluna/minerva/internal/app"
	"aluna/minerva/migrations"
	"aluna/minerva/model"
	"aluna/minerva/policy"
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
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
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

// SchemaVersion is the user_version seen at open.
func (s *ReadStore) SchemaVersion() int { return s.version }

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
func (s *ReadStore) Close() error { return s.db.Close() }
