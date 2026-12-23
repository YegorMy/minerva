// Package sqlite implements atomic canonical storage and the initial FTS projection.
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
	"sync"
	"time"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"
)

type Store struct {
	readerDB     *sql.DB      // short WAL reads and the cache worker
	scanDB       *sql.DB      // long lexical/dense candidate scans; nil without a writable owner
	readerAccess sync.RWMutex // excludes deletion/quarantine and Close, independently of import

	cardCacheMu sync.Mutex
	cardCache   map[string]*cardGraph
	cardWake    chan struct{}
	db          *sql.DB
	mu          sync.Mutex
	lock        *os.File
	journal     *os.File
	blobs       app.BlobStore
	root        string
	quarantined bool
	gate        policy.Gate
	freshness   model.FreshnessBudget
	ownerRAM    *ownerVectorCache // guarded by mu, worker lives with the owner
	vectorRAM   *vectorRAM        // only the immutable, shared-locked read runtime
	// Test seams of the jobs core: an error from faultBeforeCommit rolls the transaction back;
	// an error from faultAfterCommit is returned after a successful commit (lost reply).
	faultBeforeCommit func(op string) error
	faultAfterCommit  func(op string) error
}

func Open(ctx context.Context, root string, blobs app.BlobStore, gates ...policy.Gate) (_ *Store, err error) {
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if info, e := os.Lstat(root); e == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("data directory must not be a symlink")
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err = os.Chmod(root, 0700); err != nil {
		return nil, err
	}
	s := &Store{root: root, blobs: blobs}
	if len(gates) > 1 {
		return nil, fmt.Errorf("at most one policy gate is supported")
	}
	if len(gates) == 1 {
		s.gate = gates[0]
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	lockPath := filepath.Join(root, ".lock")
	if info, e := os.Lstat(lockPath); e == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("store lock must not be a symlink")
	}
	s.lock, err = os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(s.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("data directory is already in use: %w", err)
	}
	path := filepath.Join(root, "minerva.db")
	if info, e := os.Lstat(path); e == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("database must not be a symlink")
	}
	u := url.URL{Scheme: "file", Path: path}
	// Automatic PASSIVE checkpoints bound retained WAL after reset, not a WAL pinned by readers.
	s.db, err = sql.Open("sqlite", u.String()+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)&_pragma=wal_autocheckpoint(1000)&_pragma=journal_size_limit(67108864)")
	if err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	if err = s.db.PingContext(ctx); err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	var version int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	if version < 0 || version > migrations.Version {
		return nil, fmt.Errorf("unsupported schema version %d", version)
	}
	for version < migrations.Version {
		var tx *sql.Tx
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, migrations.Ordered[version]); err != nil {
			tx.Rollback()
			return nil, err
		}
		if version == 4 {
			// 005 moves legacy memory into beliefs and drops the old tables in the SAME transaction.
			if err = transferLegacyMemory(ctx, tx); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("migration 005: %w", err)
			}
		}
		if version == 11 {
			if err = transferCaptureSets(ctx, tx); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("migration 012: %w", err)
			}
		}
		if version == 38 {
			if err = backfillJournalAreas(ctx, tx); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("migration 039: %w", err)
			}
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		version++
	}
	readerDSN := u.String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	s.readerDB, err = sql.Open("sqlite", readerDSN)
	if err != nil {
		return nil, err
	}
	s.readerDB.SetMaxOpenConns(4)
	s.scanDB, err = sql.Open("sqlite", readerDSN)
	if err != nil {
		return nil, err
	}
	s.scanDB.SetMaxOpenConns(4)
	s.cardWake = make(chan struct{}, 1)
	if err = s.ensureContexts(ctx); err != nil {
		return nil, err
	}
	if err = s.failInterruptedGenerations(ctx); err != nil {
		return nil, err
	}
	// Dangling extraction attempts whose owner's lease has expired become explicit unknowns.
	if err = s.recoverAll(ctx); err != nil {
		return nil, err
	}
	journalPath := filepath.Join(root, "deletions.jsonl")
	if info, e := os.Lstat(journalPath); e == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("deletion journal must not be a symlink")
	}
	s.journal, err = os.OpenFile(journalPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if err = s.journal.Sync(); err != nil {
		return nil, err
	}
	d, e := os.Open(root)
	if e != nil {
		return nil, e
	}
	err = d.Sync()
	d.Close()
	if err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(s.journal)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	journalArtifacts := map[string]bool{}
	for scanner.Scan() {
		var entry deletionEntry
		if err = json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, fmt.Errorf("invalid deletion journal; store remains quarantined")
		}
		if entry.ArtifactID == "" || entry.SpaceID == "" {
			return nil, fmt.Errorf("invalid deletion journal entry")
		}
		journalArtifacts[entry.ArtifactID] = true
		for _, id := range entry.Artifacts {
			journalArtifacts[id] = true
		}
		if err = s.applyDeletion(ctx, entry); err != nil {
			return nil, err
		}
	}
	if err = scanner.Err(); err != nil {
		return nil, err
	}
	// A journal rolled back independently of the DB must not silently weaken policy.
	var rows *sql.Rows
	rows, err = s.db.QueryContext(ctx, "SELECT id FROM tombstones WHERE kind='artifact'")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !journalArtifacts[id] {
			rows.Close()
			return nil, fmt.Errorf("deletion journal is missing committed policy; store remains quarantined")
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if _, err = s.journal.Seek(0, 2); err != nil {
		return nil, err
	}
	// Purge is retryable: deny-on-read policy was already applied during replay.
	if err = s.purgeDeleted(ctx); err != nil {
		return nil, fmt.Errorf("deleted artifact purge failed: %w", err)
	}
	return s, nil
}

func (s *Store) authorize(ctx context.Context, auth model.Auth, space string, operation policy.Operation, object string) error {
	return policy.Authorize(ctx, s.gate, policy.Request{Auth: auth, Operation: operation, SpaceID: space, ObjectID: object})
}

// lockPrimary records primary connection contention for traced owner operations.
func (s *Store) lockPrimary(ctx context.Context) func() { return ownertrace.From(ctx).Lock(&s.mu) }

func (s *Store) ready() error {
	if s.quarantined || s.db == nil {
		return fmt.Errorf("store is non-serving; reopen to reconcile deletion state")
	}
	return nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	cache := s.ownerRAM
	if cache != nil {
		cache.cancel()
	}
	s.mu.Unlock()
	if cache != nil {
		<-cache.done
	}
	s.readerAccess.Lock()
	defer s.readerAccess.Unlock()
	if s.readerDB != nil {
		s.readerDB.Close()
		s.readerDB = nil
	}
	if s.scanDB != nil {
		s.scanDB.Close()
		s.scanDB = nil
	}
	s.cardCache = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vectorRAM = nil
	s.ownerRAM = nil
	var err error
	if s.db != nil {
		err = s.db.Close()
		s.db = nil
	}
	if s.journal != nil {
		e := s.journal.Close()
		if err == nil {
			err = e
		}
		s.journal = nil
	}
	if s.lock != nil {
		unix.Flock(int(s.lock.Fd()), unix.LOCK_UN)
		e := s.lock.Close()
		if err == nil {
			err = e
		}
		s.lock = nil
	}
	return err
}

func audit(ctx context.Context, tx querier, principal, operation, target string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO audit_events(principal,operation,target_id,recorded_at) VALUES(?,?,?,?)", principal, operation, target, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}
