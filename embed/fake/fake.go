// Package fake provides a deterministic bag-of-words hash for contract tests.
// Its vectors are not multilingual semantic embeddings and must not be used to
// report semantic retrieval quality. No model, network or credentials are used.
package fake

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
)

type Embedder struct{}

func (*Embedder) DocumentReusePolicy() string { return "fake/v1" }

func New() *Embedder { return &Embedder{} }
func (*Embedder) Profile() model.EmbeddingProfile {
	p := model.EmbeddingProfile{Provider: "fake", Model: "hash-bow-contract-only", ModelRevision: "1", Dimensions: 64, Metric: "cosine", Normalized: true, Tokenizer: "utf8-bytes@1", MaxTokens: 8192}
	p.ID = model.EmbeddingProfileID(p)
	return p
}

// Texts arrive prepared by retrieval (query/document prefix already applied).
func (e *Embedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	var calls, tokens int64
	usage := model.Usage{Calls: &calls, InputTokens: &tokens}
	if err := ctx.Err(); err != nil {
		return nil, usage, err
	}
	if kind != embed.KindQuery && kind != embed.KindDocument {
		return nil, usage, fmt.Errorf("invalid embedding kind: %w", model.ErrInvalid)
	}
	p := e.Profile()
	for _, text := range texts {
		if !utf8.ValidString(text) || len(text) > p.MaxTokens {
			return nil, usage, fmt.Errorf("invalid or overlong fake input: %w", model.ErrInvalid)
		}
	}
	vectors := make([][]float32, 0, len(texts))
	if len(texts) > 0 {
		calls = 1
	}
	for _, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, usage, err
		}
		tokens += int64(len(text))
		v := make([]float32, p.Dimensions)
		words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
		if len(words) == 0 {
			words = []string{text}
		}
		for _, word := range words {
			h := sha256.Sum256([]byte(word))
			v[int(binary.LittleEndian.Uint32(h[:4]))%len(v)]++
		}
		var square float64
		for _, x := range v {
			square += float64(x) * float64(x)
		}
		norm := math.Sqrt(square)
		for i := range v {
			v[i] = float32(float64(v[i]) / norm)
		}
		vectors = append(vectors, v)
	}
	return vectors, usage, nil
}
