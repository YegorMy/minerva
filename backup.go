package minerva

import (
	"context"
	"fmt"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// Backup creates a private, consistent backup using the local SQLite backend.
func (s *Service) Backup(ctx context.Context, auth model.Auth, destination string) error {
	store, ok := s.core.Repo.(storage.BackupBackend)
	if !ok {
		return fmt.Errorf("backup unsupported for injected repository")
	}
	return store.Backup(ctx, auth, destination)
}

// Restore verifies and replays a backup into a new destination. currentJournal
// must be an explicitly supplied, trusted deletion journal; its freshness is
// the caller's responsibility and cannot be inferred from an offline package.
func Restore(ctx context.Context, backupDir, destination, currentJournal string) error {
	return sqlite.Restore(ctx, backupDir, destination, currentJournal)
}
