package projection

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
	_ "modernc.org/sqlite"
)

// Reader is a read-only, immutable view of a Minerva database file. It never runs migrations,
// never takes a lock file, never uses a WAL and never reads blob contents. The snapshot is
// opened ONLY through it, after its sha256 was checked, and re-hashed before the result is used.
type Reader struct {
	db     *sql.DB
	path   string
	sha    string
	mu     sync.Mutex
	closed bool
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && hex.EncodeToString(b) == s
}

// openImmutable opens path read-only and immutable after refusing any sidecar file that an
// immutable open would silently ignore.
func openImmutable(ctx context.Context, path string, noWalCode string) (*sql.DB, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, refuse("snapshot_unreadable")
	}
	for _, side := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(path + side); err == nil {
			return nil, refuse(noWalCode)
		}
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1&_pragma=query_only(1)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, refuse("snapshot_unreadable")
	}
	db.SetMaxOpenConns(1)
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		db.Close()
		return nil, refuse("snapshot_unreadable")
	}
	if version < 3 || version > migrations.Version {
		db.Close()
		return nil, refuse("snapshot_unsupported")
	}
	return db, nil
}

// OpenSnapshot checks the file's sha256 against expectSHA BEFORE opening it.
func OpenSnapshot(ctx context.Context, path, expectSHA string) (*Reader, error) {
	if !isHex64(expectSHA) {
		return nil, refuse("snapshot_sha_mismatch")
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return nil, refuse("snapshot_unreadable")
	}
	sum, err := fileSHA(path)
	if err != nil {
		return nil, refuse("snapshot_unreadable")
	}
	if sum != expectSHA {
		return nil, refuse("snapshot_sha_mismatch")
	}
	db, err := openImmutable(ctx, path, "snapshot_has_wal")
	if err != nil {
		return nil, err
	}
	return &Reader{db: db, path: path, sha: sum}, nil
}

// openStoreReader opens the minerva.db of a projected store directory.
func openStoreReader(ctx context.Context, dir string) (*Reader, error) {
	path := dir + string(os.PathSeparator) + "minerva.db"
	db, err := openImmutable(ctx, path, "store_has_wal")
	if err != nil {
		if Code(err) == "snapshot_unreadable" || Code(err) == "snapshot_unsupported" {
			return nil, refuse("store_unreadable")
		}
		return nil, err
	}
	return &Reader{db: db, path: path}, nil
}

// SHA256 is the verified hash of the snapshot file.
func (r *Reader) SHA256() string { return r.sha }

// Recheck re-hashes the file: it must still equal the hash checked at open.
func (r *Reader) Recheck() error {
	if r.sha == "" {
		return nil
	}
	sum, err := fileSHA(r.path)
	if err != nil || sum != r.sha {
		return refuse("snapshot_changed")
	}
	for _, side := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(r.path + side); err == nil {
			return refuse("snapshot_changed")
		}
	}
	return nil
}

// Close is idempotent.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	return r.db.Close()
}

// Conversation reads one non-deleted conversation row; ErrNotFound when absent.
func (r *Reader) Conversation(ctx context.Context, id string) (model.Conversation, error) {
	var c model.Conversation
	var deleted int
	err := r.db.QueryRowContext(ctx, `SELECT id,space_id,provider,origin,external_id,title,parent_id,active_leaf_event_id,deleted FROM conversations WHERE id=?`, id).
		Scan(&c.ID, &c.SpaceID, &c.Provider, &c.Origin, &c.ExternalID, &c.Title, &c.ParentID, &c.ActiveLeafEventID, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return c, model.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if deleted != 0 {
		return c, refuse("source_deleted")
	}
	return c, nil
}

// EventCount counts the live events of a conversation (path and off-path).
func (r *Reader) EventCount(ctx context.Context, convID string) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE conversation_id=? AND deleted=0", convID).Scan(&n)
	return n, err
}

// Load reads the CURRENT revision of an event verbatim, with all its occurrences.
func (r *Reader) Load(ctx context.Context, id string) (PathRow, bool, error) {
	var row PathRow
	var deleted int
	var rev int64
	var body, raw, partRaw []byte
	pe := &row.Row
	err := r.db.QueryRowContext(ctx, `SELECT e.conversation_id,e.current_revision,e.deleted,v.artifact_id,v.digest,v.body,v.raw,v.part_raw
 FROM events e JOIN event_revisions v ON v.event_id=e.id AND v.revision=e.current_revision WHERE e.id=?`, id).
		Scan(&pe.ConversationID, &rev, &deleted, &pe.ArtifactID, &pe.Digest, &body, &raw, &partRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	if deleted != 0 {
		return row, false, refuse("source_deleted")
	}
	pe.ID, pe.Revision, pe.Body, pe.Raw, pe.PartRaw = id, rev, body, raw, partRaw
	if err := json.Unmarshal(body, &row.Event); err != nil || row.Event.ID != id {
		return row, false, nil
	}
	row.Event.Revision = rev
	row.Event.ArtifactID = pe.ArtifactID
	rs, err := r.db.QueryContext(ctx, "SELECT artifact_id,locator,ordinal FROM occurrences WHERE event_id=? AND revision=? ORDER BY artifact_id,locator", id, rev)
	if err != nil {
		return row, false, err
	}
	defer rs.Close()
	for rs.Next() {
		var o storage.ProjectionOccurrence
		if err := rs.Scan(&o.ArtifactID, &o.Locator, &o.Ordinal); err != nil {
			return row, false, err
		}
		pe.Occurrences = append(pe.Occurrences, o)
	}
	return row, true, rs.Err()
}

// Artifact reads placeholder metadata only: id, space, digest and size. The blob column is
// never selected.
func (r *Reader) Artifact(ctx context.Context, id string) (storage.ProjectionArtifact, error) {
	var a storage.ProjectionArtifact
	var deleted int
	err := r.db.QueryRowContext(ctx, "SELECT id,space_id,digest,size,deleted FROM artifacts WHERE id=?", id).Scan(&a.ID, &a.SpaceID, &a.Digest, &a.Size, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return a, refuse("artifact_missing")
	}
	if err != nil {
		return a, err
	}
	if deleted != 0 {
		return a, refuse("artifact_deleted")
	}
	return a, nil
}

func hiddenFlag(raw []byte) bool {
	var m struct {
		Metadata struct {
			Hidden any `json:"is_visually_hidden_from_conversation"`
		} `json:"metadata"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	switch v := m.Metadata.Hidden.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return false
}

func blankText(s string) bool { return strings.TrimSpace(s) == "" }
