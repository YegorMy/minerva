// Package embed is the replaceable embedding contract; adapters live elsewhere.
package embed

import (
	"context"
	"github.com/YegorMy/minerva/model"
)

const (
	KindQuery    = "query"
	KindDocument = "document"
)

// DocumentReusePolicy identifies extra input acceptance rules outside Profile.
// An adapter that cannot identify those rules always embeds fresh documents.
func DocumentReusePolicy(e Embedder) string {
	if p, ok := e.(interface{ DocumentReusePolicy() string }); ok {
		return p.DocumentReusePolicy()
	}
	return ""
}

// Embedder turns texts into dense vectors under one fixed profile.
type Embedder interface {
	Profile() model.EmbeddingProfile
	// Embed fails on over-long input (never truncates); on cancellation it returns ctx.Err().
	Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error)
}
