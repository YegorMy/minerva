package retrieval

import (
	"context"
	"fmt"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// A build may return only the generation named by its caller's publication
// precondition. A missing receipt (including pre-migration rows) is a cold start.
func (e *Engine) evidenceBase(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, bool, error) {
	if s, ok := e.store.(storage.EvidenceReuse); ok {
		return s.ActiveEvidenceBase(ctx, auth, space, kind)
	}
	return model.GenerationManifest{}, false, nil
}

func (e *Engine) documentVectors(ctx context.Context, auth model.Auth, profile model.EmbeddingProfile, donor model.GenerationManifest, batch buildBuffer) ([][]float32, int, error) {
	if donor.ID == "" {
		v, err := e.embedded(ctx, profile, embed.KindDocument, batch.raw)
		return v, 0, err
	}
	hashes := make([]string, len(batch.docs))
	for i, d := range batch.docs {
		hashes[i] = d.SourceSHA256
		if profile.DocumentPrep != "" {
			hashes[i] = hashText(profile.DocumentPrep + batch.raw[i])
		}
	}
	found, err := e.store.(storage.EvidenceReuse).EvidenceVectorsByInput(ctx, auth, donor, hashes)
	if err != nil {
		return nil, 0, err
	}
	v := make([][]float32, len(hashes))
	var misses []string
	var indices []int
	for i, h := range hashes {
		if cached, ok := found[h]; ok {
			v[i] = cached
			continue
		}
		misses = append(misses, batch.raw[i])
		indices = append(indices, i)
	}
	if len(misses) > 0 {
		fresh, err := e.embedded(ctx, profile, embed.KindDocument, misses)
		if err != nil {
			return nil, 0, err
		}
		for j, i := range indices {
			v[i] = fresh[j]
		}
	}
	if err := validateVectors(profile, v, len(batch.docs)); err != nil {
		return nil, 0, fmt.Errorf("invalid reused embedding: %w", err)
	}
	return v, len(hashes) - len(misses), nil
}
