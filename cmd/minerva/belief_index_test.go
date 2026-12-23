package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
)

func TestMemoryIndexBuildPersistsAndReplacesGeneration(t *testing.T) {
	ctx := context.Background()
	data := filepath.Join(t.TempDir(), "store")
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	s, err := minerva.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Remember(ctx, auth, model.BeliefWrite{SpaceID: "personal", RequestID: "synthetic-index", Statement: "synthetic editor uses a dark theme", RecordKind: model.RecordPreference, Basis: model.BasisUnsupported, Status: model.StatusActive})
	closeErr := s.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed: %v, close: %v", err, closeErr)
	}
	var hits atomic.Int64
	srv := embedServer(t, &hits)
	cfg := filepath.Join(t.TempDir(), "embedding.json")
	if err := os.WriteFile(cfg, []byte(localCfg(srv.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	previous := ""
	for range 2 {
		var out, errOut bytes.Buffer
		if err := execute([]string{"--data", data, "memory", "index", "build", "--space", "personal", "--embedding-config", cfg}, &out, &errOut); err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		id, _ := result["generation_id"].(string)
		if len(result) != 7 || id == "" || id == previous || result["documents"] != float64(1) || result["vectors"] != float64(1) || errOut.Len() != 0 {
			t.Fatalf("unexpected index result: %v stderr=%q", result, errOut.String())
		}
		s, err := minerva.Open(ctx, data)
		if err != nil {
			t.Fatal(err)
		}
		g, err := s.ActiveBeliefGeneration(ctx, auth, "personal", model.GenerationBeliefVector)
		closeErr := s.Close()
		if err != nil || closeErr != nil || string(g.ID) != id || g.State != model.GenerationReady {
			t.Fatalf("active generation: %+v %v %v", g, err, closeErr)
		}
		previous = id
	}
	if hits.Load() != 2 {
		t.Fatalf("embedding calls = %d, want 2", hits.Load())
	}
}

func TestMemoryIndexInvalidInputDoesNotOpenStore(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "hosted.json")
	if err := os.WriteFile(cfg, []byte(localCfg("https://example.invalid")), 0600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{nil, {"--space", "personal"}, {"--space", "personal", "--embedding-config", cfg}, {"--unknown"}} {
		var out, errOut bytes.Buffer
		data := filepath.Join(dir, "must-not-exist")
		args := append([]string{"--data", data, "memory", "index", "build"}, flags...)
		err := execute(args, &out, &errOut)
		if err == nil || out.Len() != 0 {
			t.Fatalf("accepted invalid input: %v", flags)
		}
		if len(flags) == 4 && !strings.Contains(err.Error(), "non-loopback") {
			t.Fatal(err)
		}
		if _, err := os.Stat(data); !os.IsNotExist(err) {
			t.Fatalf("invalid input opened store: %v", err)
		}
	}
}
