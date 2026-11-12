// Command minerva-owner-index builds the belief vector index for one space of an
// existing store using a loopback embedding profile. Throwaway tool for the owner bench.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed/config"
	"aluna/minerva/model"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "minerva-owner-index:", err)
		os.Exit(1)
	}
}

func run() error {
	data := flag.String("data", "", "store directory (required)")
	space := flag.String("space", "", "space name (required)")
	cfgPath := flag.String("embedding-config", "", "loopback embedding profile JSON (required)")
	flag.Parse()
	if *data == "" || *space == "" || *cfgPath == "" {
		return errors.New("--data, --space and --embedding-config are required")
	}
	cfg, err := config.Read(*cfgPath)
	if err != nil {
		return err
	}
	emb, err := config.New(cfg, config.Options{AllowHosted: false})
	if errors.Is(err, config.ErrHosted) {
		return errors.New("embedding config targets a non-loopback service; refused")
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	svc, err := minerva.Open(ctx, *data, minerva.WithEmbedder(emb))
	if err != nil {
		return err
	}
	defer svc.Close()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	cur, err := svc.ActiveBeliefGeneration(ctx, auth, *space, model.GenerationBeliefVector)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return err
	}
	start := time.Now()
	g, err := svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: *space, Kind: model.GenerationBeliefVector, ExpectedActive: cur.ID})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"generation_id": g.ID, "kind": g.Kind, "state": g.State,
		"embedding_profile_id": g.EmbeddingProfileID,
		"documents":            g.Documents, "vectors": g.Vectors,
		"elapsed_ms": time.Since(start).Milliseconds(),
	})
}
