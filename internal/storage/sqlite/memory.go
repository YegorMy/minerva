package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func validWrite(w model.MemoryWrite) bool {
	if w.SpaceID == "" || w.Statement == "" || len(w.Statement) > 1<<20 || w.Kind == "" || len(w.Kind) > 128 || w.RequestID == "" || len(w.RequestID) > 256 || len(w.Refs) > 100 {
		return false
	}
	if len(w.Reason) > 4096 {
		return false
	}
	switch w.Status {
	case "candidate", "active", "disputed", "superseded", "archived":
	default:
		return false
	}
	return (w.ID == "" && w.ExpectedRevision == 0) || (w.ID != "" && w.ExpectedRevision > 0)
}

func (s *Store) WriteMemory(ctx context.Context, auth model.Auth, w model.MemoryWrite) (model.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var m model.Memory
	if err := s.ready(); err != nil {
		return m, err
	}
	if err := s.authorize(ctx, auth, w.SpaceID, policy.MemoryWrite, w.ID); err != nil {
		return m, err
	}
	if !validWrite(w) {
		return m, model.ErrInvalid
	}
	b, err := json.Marshal(w)
	if err != nil {
		return m, err
	}
	h := sha256.Sum256(b)
	digest := hex.EncodeToString(h[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	var priorDigest, id string
	var rev int64
	err = tx.QueryRowContext(ctx, "SELECT digest,item_id,revision FROM write_requests WHERE principal=? AND request_id=?", auth.Principal, w.RequestID).Scan(&priorDigest, &id, &rev)
	if err == nil {
		if priorDigest != digest {
			return m, model.ErrConflict
		}
		var space string
		var quarantined int
		var body []byte
		if err := tx.QueryRowContext(ctx, "SELECT i.space_id,i.quarantined,r.body FROM memory_items i JOIN memory_revisions r ON r.item_id=i.id WHERE i.id=? AND r.revision=?", id, rev).Scan(&space, &quarantined, &body); err != nil {
			return m, err
		}
		if err := s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
			return m, err
		}
		if quarantined != 0 {
			return m, model.ErrDeleted
		}
		if err := s.authorizeMemorySources(ctx, tx, auth, id); err != nil {
			return m, err
		}
		err = json.Unmarshal(body, &m)
		return m, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	id = w.ID
	if id == "" {
		id = app.NewID("mem")
		rev = 1
	} else {
		var space string
		var quarantined int
		err = tx.QueryRowContext(ctx, "SELECT space_id,current_revision,quarantined FROM memory_items WHERE id=?", id).Scan(&space, &rev, &quarantined)
		if errors.Is(err, sql.ErrNoRows) {
			return m, model.ErrNotFound
		}
		if err != nil {
			return m, err
		}
		if space != w.SpaceID {
			return m, model.ErrDenied
		}
		if quarantined != 0 {
			return m, model.ErrDeleted
		}
		if rev != w.ExpectedRevision {
			return m, model.ErrConflict
		}
		rev++
	}
	for _, ref := range w.Refs {
		var space string
		var deleted int
		err := tx.QueryRowContext(ctx, `SELECT c.space_id,e.deleted FROM events e JOIN conversations c ON c.id=e.conversation_id
 JOIN event_revisions r ON r.event_id=e.id WHERE e.id=? AND r.revision=?`, ref.EventID, ref.Revision).Scan(&space, &deleted)
		if errors.Is(err, sql.ErrNoRows) {
			return m, model.ErrNotFound
		}
		if err != nil {
			return m, err
		}
		if space != w.SpaceID {
			return m, model.ErrDenied
		}
		if deleted != 0 {
			return m, model.ErrDeleted
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, ref.EventID); err != nil {
			return m, err
		}
	}
	m = model.Memory{ID: id, SpaceID: w.SpaceID, Revision: rev, Kind: w.Kind, Status: w.Status, Statement: w.Statement, Refs: w.Refs, Author: auth.Principal, Reason: w.Reason, RecordedAt: time.Now().UTC()}
	body, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memory_items(id,space_id,current_revision) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET current_revision=excluded.current_revision", id, w.SpaceID, rev); err != nil {
		return m, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memory_revisions(item_id,revision,body) VALUES(?,?,?)", id, rev, string(body)); err != nil {
		return m, err
	}
	for _, ref := range w.Refs {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO memory_refs(item_id,item_revision,event_id,event_revision) VALUES(?,?,?,?)", id, rev, ref.EventID, ref.Revision); err != nil {
			return m, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO write_requests(principal,request_id,digest,item_id,revision) VALUES(?,?,?,?,?)", auth.Principal, w.RequestID, digest, id, rev); err != nil {
		return m, err
	}
	if err := audit(ctx, tx, auth.Principal, "memory.write", id); err != nil {
		return m, err
	}
	if err := tx.Commit(); err != nil {
		return model.Memory{}, err
	}
	return m, nil
}

func (s *Store) MemoryHistory(ctx context.Context, auth model.Auth, id string) ([]model.Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	var space string
	var quarantined int
	err := s.db.QueryRowContext(ctx, "SELECT space_id,quarantined FROM memory_items WHERE id=?", id).Scan(&space, &quarantined)
	if errors.Is(err, sql.ErrNoRows) {
		if !auth.Owner {
			return nil, model.ErrDenied
		}
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.MemoryHistory, id); err != nil {
		return nil, err
	}
	if quarantined != 0 {
		return nil, model.ErrDeleted
	}
	if err := s.authorizeMemorySources(ctx, s.db, auth, id); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT body FROM memory_revisions WHERE item_id=? ORDER BY revision LIMIT 1001", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []model.Memory{}
	for rows.Next() {
		if len(result) == 1000 {
			return nil, model.ErrInvalid
		}
		var body []byte
		var m model.Memory
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

type referenceReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Derived content retains the current protection of every recorded source root,
// including roots in earlier revisions. Explicit declassification is not in v0.
func (s *Store) authorizeMemorySources(ctx context.Context, q referenceReader, auth model.Auth, id string) error {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT r.event_id,c.space_id,e.deleted FROM memory_refs r
 JOIN events e ON e.id=r.event_id JOIN conversations c ON c.id=e.conversation_id WHERE r.item_id=?`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event, space string
		var deleted int
		if err := rows.Scan(&event, &space, &deleted); err != nil {
			return err
		}
		if deleted != 0 {
			return model.ErrDeleted
		}
		if err := s.authorize(ctx, auth, space, policy.SourceRead, event); err != nil {
			return err
		}
	}
	return rows.Err()
}
