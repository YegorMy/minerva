package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"aluna/minerva/internal/app"
	"aluna/minerva/policy"
)

// ReadStore is a read-only handle for `extract status` (RFC-014 P2.4a §3.4).
type ReadStore struct{}

// OpenReadOnly opens an existing database without flock, migration or recovery.
func OpenReadOnly(ctx context.Context, root string, blobs app.BlobStore, gates ...policy.Gate) (*ReadStore, error) {
	return nil, errors.New("sqlite: OpenReadOnly not implemented")
}

// SchemaVersion is the user_version seen at open.
func (s *ReadStore) SchemaVersion() int { return 0 }

// ReadTx runs fn inside ONE read transaction (a consistent snapshot).
func (s *ReadStore) ReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return errors.New("sqlite: ReadTx not implemented")
}

// Close releases the handle.
func (s *ReadStore) Close() error { return nil }
