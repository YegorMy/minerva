// Package rerank is the replaceable reranking contract; adapters live elsewhere.
package rerank

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/YegorMy/minerva/model"
)

// Reranker scores (query, document) pairs under one fixed profile. Scores are comparable only
// within one profile and one call.
type Reranker interface {
	Profile() model.RerankerProfile
	// Rerank returns exactly one finite score per input document, in input order.
	// No truncated or unverified score is ever returned as success: a pair that the profile's
	// PairBound method cannot prove untruncated is an error. Depending on that method the check
	// happens before the call or after it, so verification may cost extra requests.
	// On cancellation it returns ctx.Err().
	Rerank(ctx context.Context, query string, docs []string) ([]float64, model.RerankUsage, error)
}

// ValidateScores checks that scores has exactly n entries, all finite. Errors wrap model.ErrInvalid.
func ValidateScores(n int, scores []float64) error {
	if len(scores) != n {
		return fmt.Errorf("rerank: got %d scores for %d documents: %w", len(scores), n, model.ErrInvalid)
	}
	for _, s := range scores {
		if math.IsNaN(s) || math.IsInf(s, 0) {
			return fmt.Errorf("rerank: non-finite score: %w", model.ErrInvalid)
		}
	}
	return nil
}

// Order returns indexes sorted by score descending, ties broken by keys ascending. keys are
// canonical span keys: len(keys) must equal len(scores) and keys must be unique, otherwise it
// returns an error wrapping model.ErrInvalid. Scores must be finite (see ValidateScores).
func Order(scores []float64, keys []string) ([]int, error) {
	if len(keys) != len(scores) {
		return nil, fmt.Errorf("rerank: %d keys for %d scores: %w", len(keys), len(scores), model.ErrInvalid)
	}
	if err := ValidateScores(len(scores), scores); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			return nil, fmt.Errorf("rerank: duplicate key: %w", model.ErrInvalid)
		}
		seen[k] = struct{}{}
	}
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		i, j := idx[a], idx[b]
		if scores[i] != scores[j] {
			return scores[i] > scores[j]
		}
		return keys[i] < keys[j]
	})
	return idx, nil
}
