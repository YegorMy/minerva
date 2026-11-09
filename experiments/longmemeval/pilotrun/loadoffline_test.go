package pilotrun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The offline loader verifies every pin but builds no backend or ranker, and never creates the
// parent blind seed: a missing seed is damaged evidence of a finished run.
func TestLoadEnvOfflineBuildsNoBackendAndNeverCreatesTheSeed(t *testing.T) {
	p := newPreflight(t)
	p.build(t)
	seed := filepath.Join(p.runRoot, "private", "blind-seed")
	if _, err := LoadEnvOffline(p.cfg); err == nil || !strings.Contains(err.Error(), "blind seed") {
		t.Fatalf("missing seed must be refused: %v", err)
	}
	if _, err := os.Stat(seed); err == nil {
		t.Fatal("the offline loader created the seed")
	}
	if _, err := LoadEnv(p.cfg, false, false); err != nil { // the ordinary path still creates it
		t.Fatal(err)
	}
	e, err := LoadEnvOffline(p.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Backends) != 0 || e.Ranker != nil || len(e.Settings) != 4 || len(e.BlindSeed) != 32 {
		t.Fatalf("backends %d ranker %v settings %d", len(e.Backends), e.Ranker, len(e.Settings))
	}
	// pins are still enforced offline
	if err := os.WriteFile(p.settings[e.M.Judge.ProfileID], []byte(`{"provider":"claude-cli"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEnvOffline(p.cfg); err == nil {
		t.Fatal("a changed settings file was accepted offline")
	}
}
