package minerva

import (
	"context"
	"fmt"

	"github.com/YegorMy/minerva/model"
)

// BuildBeliefIndex publishes a belief_lexical or belief_vector generation. It
// requires owner authority and a complete memory/control snapshot. The default
// projection keeps whole Statements up to 64 KiB; oversized or unverified heads
// refuse publication. ExpectedManifestSHA256 is source-only and rejected here.
func (s *Service) BuildBeliefIndex(ctx context.Context, auth model.Auth, req model.BuildRequest) (model.GenerationManifest, error) {
	if s.engine == nil {
		return model.GenerationManifest{}, fmt.Errorf("belief index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.BuildBeliefs(ctx, auth, req)
}

// ActiveBeliefGeneration returns the exact active generation for a belief kind.
// Pass its ID as ExpectedActive when replacing it; an empty ID asserts absence.
func (s *Service) ActiveBeliefGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error) {
	if s.engine == nil || kind != model.GenerationBeliefLexical && kind != model.GenerationBeliefVector {
		return model.GenerationManifest{}, model.ErrInvalid
	}
	return s.engine.ActiveGeneration(ctx, auth, space, kind)
}

// Recall returns current canonical beliefs, protected by memory and source policy.
// Auto selects dense-only when a belief-vector generation exists, otherwise hybrid
// over available belief indexes. Explicit rerank and identifier-priority strategies
// are unsupported in M1a.2; they do not fall back. Multiple queries share one budget.
func (s *Service) Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (model.RecallResult, error) {
	if s.engine == nil {
		return model.RecallResult{}, fmt.Errorf("belief index unavailable: %w", model.ErrInvalid)
	}
	return s.engine.Recall(ctx, auth, req)
}
