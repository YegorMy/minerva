package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"aluna/minerva/model"
	"aluna/minerva/policy"
	"aluna/minerva/storage"
)

func (s *Store) SyncImport(ctx context.Context, auth model.Auth, space, provider, origin, input, fingerprint string, ingest func(storage.ImportWriter) (model.ImportReceipt, error)) (model.ImportReceipt, error) {
	var receipt model.ImportReceipt
	err := s.txn(ctx, "sync_import", func(q querier) error {
		if err := s.authorize(ctx, auth, space, policy.SourceIngest, ""); err != nil {
			return err
		}
		var last string
		err := q.QueryRowContext(ctx, "SELECT fingerprint FROM sync_inputs WHERE space_id=? AND provider=? AND origin=? AND input=?", space, provider, origin, input).Scan(&last)
		if err == nil && last == fingerprint {
			receipt = model.ImportReceipt{Provider: provider, Status: "unchanged"}
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		receipt, err = ingest(importWriter{s, q})
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `INSERT INTO sync_inputs(space_id,provider,origin,input,fingerprint) VALUES(?,?,?,?,?)
 ON CONFLICT(space_id,provider,origin,input) DO UPDATE SET fingerprint=excluded.fingerprint`, space, provider, origin, input, fingerprint)
		return err
	})
	if err != nil {
		return model.ImportReceipt{}, err
	}
	return receipt, nil
}
