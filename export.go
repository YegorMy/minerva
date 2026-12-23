package minerva

import (
	"context"
	"fmt"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// Export writes a private portable JSONL file for one authorized space. The
// bundled format includes exact event JSON bytes but not raw artifact blobs;
// use Backup for complete database/blob recovery. Existing paths are refused.
func (s *Service) Export(ctx context.Context, auth model.Auth, space, destination string) error {
	exporter, ok := s.core.Repo.(storage.ExportBackend)
	if !ok {
		return fmt.Errorf("portable export unsupported for injected repository")
	}
	return exporter.Export(ctx, auth, space, destination)
}
