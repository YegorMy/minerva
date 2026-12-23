package main

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/config"
	"github.com/YegorMy/minerva/model"
)

// Keep the former owner-index tool's loopback-only policy before opening a store.
func loadLoopbackEmbedder(path string) (embed.Embedder, error) {
	cfg, err := config.Read(path)
	if err != nil {
		return nil, err
	}
	emb, err := config.New(cfg, config.Options{AllowHosted: false})
	if errors.Is(err, config.ErrHosted) {
		return nil, errors.New("embedding config targets a non-loopback service; refused")
	}
	return emb, err
}

func runBeliefIndexBuild(ctx context.Context, svc *minerva.Service, auth model.Auth, space string, out io.Writer) error {
	cur, err := svc.ActiveBeliefGeneration(ctx, auth, space, model.GenerationBeliefVector)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	start := time.Now()
	g, err := svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: space, Kind: model.GenerationBeliefVector, ExpectedActive: cur.ID})
	if err != nil {
		return err
	}
	return encode(out, map[string]any{
		"generation_id": g.ID, "kind": g.Kind, "state": g.State,
		"embedding_profile_id": g.EmbeddingProfileID,
		"documents":            g.Documents, "vectors": g.Vectors,
		"elapsed_ms": time.Since(start).Milliseconds(),
	})
}
