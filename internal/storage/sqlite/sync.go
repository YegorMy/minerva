package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

func (s *Store) SyncFiles(ctx context.Context, auth model.Auth, space, provider, origin string) (map[string]storage.SyncFileState, error) {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.input,i.fingerprint,c.stamp,c.verified_at,c.relative_name,COALESCE(e.end_offset,0),j.input IS NOT NULL FROM sync_inputs i JOIN sync_file_checks c USING(space_id,provider,origin,input) LEFT JOIN sync_jsonl_cursors j USING(space_id,provider,origin,input) LEFT JOIN sync_jsonl_erased_prefix e USING(space_id,provider,origin,input) WHERE i.space_id=? AND i.provider=? AND i.origin=?`, space, provider, origin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]storage.SyncFileState)
	for rows.Next() {
		var id string
		var state storage.SyncFileState
		if err := rows.Scan(&id, &state.Fingerprint, &state.Stamp, &state.VerifiedAt, &state.Name, &state.ErasedPrefixEnd, &state.HasCursor); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (s *Store) SyncCursor(ctx context.Context, auth model.Auth, space, provider, origin, input string) ([]byte, error) {
	defer s.lockPrimary(ctx)()
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
		return nil, err
	}
	var b []byte
	err := s.db.QueryRowContext(ctx, "SELECT cursor FROM sync_jsonl_cursors WHERE space_id=? AND provider=? AND origin=? AND input=?", space, provider, origin, input).Scan(&b)
	return b, err
}

func (s *Store) SyncImport(ctx context.Context, auth model.Auth, space, provider, origin, input string, previous storage.SyncFileState, state *storage.SyncFileState, replay bool, ingest func(storage.ImportWriter) (model.ImportReceipt, error)) (model.ImportReceipt, error) {
	var receipt model.ImportReceipt
	err := s.txn(ctx, "sync_import", func(q querier) error {
		if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
			return err
		}
		var last, stamp string
		var hasCursor bool
		var erasedEnd int64
		err := q.QueryRowContext(ctx, `SELECT i.fingerprint,COALESCE(c.stamp,''),COALESCE(e.end_offset,0),j.input IS NOT NULL FROM sync_inputs i LEFT JOIN sync_file_checks c USING(space_id,provider,origin,input) LEFT JOIN sync_jsonl_cursors j USING(space_id,provider,origin,input) LEFT JOIN sync_jsonl_erased_prefix e USING(space_id,provider,origin,input) WHERE i.space_id=? AND i.provider=? AND i.origin=? AND i.input=?`, space, provider, origin, input).Scan(&last, &stamp, &erasedEnd, &hasCursor)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if last != previous.Fingerprint || stamp != previous.Stamp || hasCursor != previous.HasCursor || erasedEnd != previous.ErasedPrefixEnd {
			return model.ErrConflict
		}
		if err == nil && last == state.Fingerprint && !replay {
			receipt = model.ImportReceipt{Provider: provider, Status: "unchanged"}
		} else {
			receipt, err = ingest(importWriter{s, q})
			if err != nil {
				return err
			}
			if _, err = q.ExecContext(ctx, `INSERT INTO sync_inputs(space_id,provider,origin,input,fingerprint) VALUES(?,?,?,?,?)
 ON CONFLICT(space_id,provider,origin,input) DO UPDATE SET fingerprint=excluded.fingerprint`, space, provider, origin, input, state.Fingerprint); err != nil {
				return err
			}
		}
		_, err = q.ExecContext(ctx, `INSERT INTO sync_file_checks(space_id,provider,origin,input,stamp,verified_at,relative_name) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(space_id,provider,origin,input) DO UPDATE SET stamp=excluded.stamp,verified_at=excluded.verified_at,relative_name=excluded.relative_name`, space, provider, origin, input, state.Stamp, state.VerifiedAt, state.Name)
		if err != nil {
			return err
		}
		if state.ErasedPrefixEnd != 0 {
			// The deletion transaction created this marker and removed its cursor.
			_, err = q.ExecContext(ctx, "UPDATE sync_jsonl_erased_prefix SET end_offset=? WHERE space_id=? AND provider=? AND origin=? AND input=?", state.ErasedPrefixEnd, space, provider, origin, input)
			return err
		}
		if state.Cursor != nil {
			_, err = q.ExecContext(ctx, `INSERT INTO sync_jsonl_cursors(space_id,provider,origin,input,cursor)
 VALUES(?,?,?,?,?) ON CONFLICT(space_id,provider,origin,input) DO UPDATE SET cursor=excluded.cursor`, space, provider, origin, input, state.Cursor)
			if err == nil && state.ArtifactID != "" {
				_, err = q.ExecContext(ctx, `INSERT OR IGNORE INTO sync_jsonl_artifacts(artifact_id,space_id,provider,origin,input) VALUES(?,?,?,?,?)`, state.ArtifactID, space, provider, origin, input)
			}
		} else if previous.HasCursor {
			_, err = q.ExecContext(ctx, "DELETE FROM sync_jsonl_cursors WHERE space_id=? AND provider=? AND origin=? AND input=?", space, provider, origin, input)
		}

		return err
	})
	if err != nil {
		return model.ImportReceipt{}, err
	}
	return receipt, nil
}
