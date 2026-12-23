package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/YegorMy/minerva/model"
)

// transferCaptureSets copies exact v11 bytes, never re-serializes WindowRefs.
// The caller owns the migration transaction: any failure keeps schema 11 and all
// original rows. Read one set at a time rather than retain the whole corpus.
func transferCaptureSets(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT work_key,epoch,window_set_json FROM extraction_captures")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		var epoch int64
		if err := rows.Scan(&key, &epoch, &raw); err != nil {
			return err
		}
		hash := shaHex([]byte(raw))
		if _, err := tx.ExecContext(ctx, `INSERT INTO extraction_window_sets(sha256,window_set_json)
 VALUES(?,?) ON CONFLICT(sha256) DO NOTHING`, hash, raw); err != nil {
			return err
		}
		var stored string
		if err := tx.QueryRowContext(ctx, "SELECT window_set_json FROM extraction_window_sets WHERE sha256=?", hash).Scan(&stored); err != nil {
			return err
		}
		if stored != raw {
			return model.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO extraction_captures_v12
 SELECT work_key,epoch,job_id,config_id,window_key,source_digest,window_set_digest,
 wire_sha256,wire_bytes,window_json,?,guard_sha,guard_json,created_at
 FROM extraction_captures WHERE work_key=? AND epoch=?`, hash, key, epoch); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var oldCount, newCount int64
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM extraction_captures),
 (SELECT count(*) FROM extraction_captures_v12)`).Scan(&oldCount, &newCount); err != nil {
		return err
	}
	if oldCount != newCount {
		return fmt.Errorf("capture count mismatch (%d != %d): %w", oldCount, newCount, model.ErrConflict)
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE extraction_captures;
 ALTER TABLE extraction_captures_v12 RENAME TO extraction_captures;`)
	return err
}
