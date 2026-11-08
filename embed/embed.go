// Package embed is the replaceable embedding contract; adapters live elsewhere.
package embed

import (
	"aluna/minerva/model"
	"context"
)

const (
	KindQuery    = "query"
	KindDocument = "document"
)

// Embedder turns texts into dense vectors under one fixed profile.
type Embedder interface {
	Profile() model.EmbeddingProfile
	// Embed fails on over-long input (never truncates); on cancellation it returns ctx.Err().
	Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error)
}
