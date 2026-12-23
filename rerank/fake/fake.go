// Package fake provides a deterministic token-overlap reranker for contract tests. Its scores
// are not relevance judgements of any model and must never be reported as retrieval quality.
// Its token counts are UTF-8 bytes (a test convention) and are no cost or quality measurement.
// No model, network or credentials are used.
package fake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

// MaxPairBytes is the byte cap on query plus one document; larger pairs are rejected.
const MaxPairBytes = 8192

// ErrOversizedPair is returned (wrapping model.ErrInvalid) for a pair over MaxPairBytes.
var ErrOversizedPair = errors.New("oversized pair")

type Reranker struct{}

func New() *Reranker { return &Reranker{} }

// Profile is a TEST profile (Provider "fake").
func (*Reranker) Profile() model.RerankerProfile {
	p := model.RerankerProfile{
		Provider: "fake", Model: "token-overlap-contract-only", ModelRevision: "1",
		Tokenizer: "utf8-bytes@1", TokenizerRevision: "1",
		MaxPairTokens: MaxPairBytes, PairBound: "utf8-bytes/1",
		ScoreConvention: model.ScoreProbability, TruncationPolicy: model.TruncationReject,
		AdapterVersion: "fake/1",
	}
	p.ID = model.RerankerProfileID(p)
	return p
}

func tokens(s string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) {
		m[w] = struct{}{}
	}
	return m
}

// Rerank scores each document as the share of distinct lowercase query tokens it contains.
func (*Reranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, model.RerankUsage, error) {
	var calls, in int64
	usage := model.RerankUsage{Calls: &calls, TotalTokens: &in}
	if err := ctx.Err(); err != nil {
		return nil, usage, err
	}
	if !utf8.ValidString(query) {
		return nil, usage, fmt.Errorf("invalid fake query: %w", model.ErrInvalid)
	}
	for _, d := range docs {
		if !utf8.ValidString(d) {
			return nil, usage, fmt.Errorf("invalid fake document: %w", model.ErrInvalid)
		}
		if len(query)+len(d) > MaxPairBytes {
			return nil, usage, fmt.Errorf("%w: %w", ErrOversizedPair, model.ErrInvalid)
		}
	}
	if len(docs) > 0 {
		calls = 1
	}
	q := tokens(query)
	scores := make([]float64, 0, len(docs))
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return nil, usage, err
		}
		in += int64(len(query) + len(d))
		dt := tokens(d)
		hit := 0
		for w := range q {
			if _, ok := dt[w]; ok {
				hit++
			}
		}
		if len(q) == 0 {
			scores = append(scores, 0)
		} else {
			scores = append(scores, float64(hit)/float64(len(q)))
		}
	}
	return scores, usage, nil
}
