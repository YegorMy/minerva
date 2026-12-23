package minerva

import (
	"context"

	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

// OpenReadOnly opens an existing idle, checkpointed current-schema store without
// creating files. It holds a shared lock against writers and performs no
// migrations, recovery, or deletion replay. Pending deletion policy is refused;
// open the store with Open to reconcile it before serving content. SQLite rejects
// writes, and no blob storage or source adapters are opened. Retrieval may still
// call an explicitly configured embedder or reranker.
func OpenReadOnly(ctx context.Context, dataDir string, options ...Option) (*Service, error) {
	return openReadOnly(ctx, dataDir, false, options...)
}

// OpenReadRuntime holds the same read-only store lock as OpenReadOnly, and lazily
// loads all cosine vectors of each queried generation into RAM. At most one
// generation per vector kind is retained; canonical data and access checks are
// still read from SQLite. Close the runtime before opening any writer.
func OpenReadRuntime(ctx context.Context, dataDir string, options ...Option) (*Service, error) {
	return openReadOnly(ctx, dataDir, true, options...)
}

func openReadOnly(ctx context.Context, dataDir string, vectorRAM bool, options ...Option) (*Service, error) {
	c, err := openConfig(options)
	if err != nil {
		return nil, err
	}
	ro, err := sqlite.OpenContentReadOnly(ctx, dataDir, readOnlyBlobs{}, c.gate)
	if err != nil {
		return nil, err
	}
	var repo *sqlite.Store
	if vectorRAM {
		repo, err = ro.ContentRuntime(ctx)
	} else {
		repo, err = ro.ContentStore(ctx)
	}
	if err != nil {
		ro.Close()
		return nil, err
	}
	s, err := New(repo, repo, readOnlyBlobs{})
	if err != nil {
		ro.Close()
		return nil, err
	}
	s.gate = c.gate
	s.projects = c.projects
	s.engine = retrieval.New(repo, s, c.embedder)
	if c.reranker != nil {
		s.engine, err = retrieval.NewWithReranker(repo, s, c.embedder, c.reranker, c.searchProfile, c.observeCandidates)
		if err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

type readOnlyBlobs struct{}

func (readOnlyBlobs) Put(context.Context, string, string, string) (string, error) {
	return "", model.ErrDenied
}
func (readOnlyBlobs) Remove(string) error { return model.ErrDenied }

// RunEvidenceVectorCache warms the polling owner's evidence space until ctx is canceled.
func (s *Service) RunEvidenceVectorCache(ctx context.Context, space string, logf func(string, ...any)) {
	if store, ok := s.core.Repo.(*sqlite.Store); ok {
		store.RunEvidenceVectorCache(ctx, space, logf)
	}
}
