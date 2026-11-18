package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/policy"
	"aluna/minerva/storage"
)

func (s *Store) SyncFiles(ctx context.Context, auth model.Auth, space, provider, origin string) (map[string]storage.SyncFileState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.input,i.fingerprint,c.stamp,c.verified_at,c.relative_name FROM sync_inputs i JOIN sync_file_checks c USING(space_id,provider,origin,input) WHERE i.space_id=? AND i.provider=? AND i.origin=?`, space, provider, origin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]storage.SyncFileState)
	for rows.Next() {
		var id string
		var state storage.SyncFileState
		if err := rows.Scan(&id, &state.Fingerprint, &state.Stamp, &state.VerifiedAt, &state.Name); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (s *Store) SyncImport(ctx context.Context, auth model.Auth, space, provider, origin, input string, state storage.SyncFileState, ingest func(storage.ImportWriter) (model.ImportReceipt, error)) (model.ImportReceipt, error) {
	var receipt model.ImportReceipt
	err := s.txn(ctx, "sync_import", func(q querier) error {
		if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
			return err
		}
		var last string
		err := q.QueryRowContext(ctx, "SELECT fingerprint FROM sync_inputs WHERE space_id=? AND provider=? AND origin=? AND input=?", space, provider, origin, input).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && last == state.Fingerprint {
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
		return err
	})
	if err != nil {
		return model.ImportReceipt{}, err
	}
	return receipt, nil
}
