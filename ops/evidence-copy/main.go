// evidence-copy publishes one evidence kind at a time for the owner's bootstrap.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/config"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

type counted struct {
	embed.Embedder
	warm  bool
	calls int64
}

func (c *counted) DocumentReusePolicy() string { return embed.DocumentReusePolicy(c.Embedder) }
func (c *counted) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if c.warm {
		return nil, model.Usage{}, errors.New("warm copy encountered an input missing from the donor")
	}
	vectors, usage, err := c.Embedder.Embed(ctx, kind, texts)
	if err == nil && usage.Calls == nil {
		return nil, usage, errors.New("unknown loopback call count")
	}
	if usage.Calls != nil {
		c.calls += *usage.Calls
	}
	return vectors, usage, err
}

func run(ctx context.Context, args []string) error {
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if len(args) == 3 && args[0] == "prune-failed" {
		store, err := openStore(ctx, args[1])
		if err != nil {
			return err
		}
		defer store.Close()
		g, err := store.OpenGeneration(ctx, auth, "owner", args[2])
		if err != nil {
			return err
		}
		if g.State != model.GenerationFailed || (g.Kind != model.GenerationLexical && g.Kind != model.GenerationVector) {
			return model.ErrConflict
		}
		return store.DeleteGeneration(ctx, auth, "owner", g.ID)
	}
	if len(args) != 4 {
		return errors.New("expected DATA CONFIG vector|lexical current|warm")
	}
	data, path, kind, mode := args[0], args[1], model.GenerationKind(args[2]), args[3]
	if (kind != model.GenerationVector && kind != model.GenerationLexical) || (mode != "current" && mode != "warm") {
		return model.ErrInvalid
	}
	settings, err := config.Read(path)
	if err != nil {
		return err
	}
	if settings.Provider != config.ProviderOpenAICompatible || settings.Hosted() {
		return errors.New("expected a pinned loopback OpenAI-compatible embedding profile")
	}
	enc, err := config.New(settings, config.Options{})
	if err != nil {
		return err
	}
	c := &counted{Embedder: enc, warm: mode == "warm"}
	if c.DocumentReusePolicy() == "" {
		return errors.New("input policy must support vector reuse")
	}
	store, err := openStore(ctx, data)
	if err != nil {
		return err
	}
	defer store.Close()
	engine := retrieval.New(store, nil, c)
	base, err := store.ActiveGeneration(ctx, auth, "owner", kind)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	req := model.BuildRequest{SpaceID: "owner", Kind: kind, ExpectedActive: base.ID, Incremental: true, WarmCopy: c.warm}
	if c.warm {
		if base.ManifestSHA256 == "" {
			return errors.New("warm copy needs a verified active manifest")
		}
		req.ExpectedManifestSHA256 = base.ManifestSHA256
	}
	g, err := engine.Build(ctx, auth, req)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Generation model.GenerationManifest `json:"generation"`
		Calls      int64                    `json:"calls"`
	}{g, c.calls})
}
func openStore(ctx context.Context, data string) (*sqlite.Store, error) {
	blobs, err := blobfs.New(filepath.Join(data, "blobs"))
	if err != nil {
		return nil, err
	}
	return sqlite.Open(ctx, data, blobs)
}
func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help") {
		fmt.Println("Usage: evidence-copy DATA CONFIG vector|lexical current|warm\n       evidence-copy prune-failed DATA GENERATION (removes one failed derived index)\nPublishes one index of space owner. current may send archive text to the configured loopback model. warm requires cached vectors. Prints a JSON receipt. Example: evidence-copy ./copy ./embedding.json vector warm")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
