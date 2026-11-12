package minerva

import (
	"context"

	"aluna/minerva/internal/retrieval"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
)

// OpenReadOnly opens an existing idle, checkpointed current-schema store without
// creating files. It holds a shared lock against writers and performs no
// migrations, recovery, or deletion replay. Pending deletion policy is refused;
// open the store with Open to reconcile it before serving content. SQLite rejects
// writes, and no blob storage or source adapters are opened. Retrieval may still
// call an explicitly configured embedder or reranker.
func OpenReadOnly(ctx context.Context, dataDir string, options ...Option) (*Service, error) {
	c, err := openConfig(options)
	if err != nil {
		return nil, err
	}
	ro, err := sqlite.OpenContentReadOnly(ctx, dataDir, readOnlyBlobs{}, c.gate)
	if err != nil {
		return nil, err
	}
	repo, err := ro.ContentStore(ctx)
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
