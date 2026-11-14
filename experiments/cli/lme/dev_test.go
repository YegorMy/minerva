package lme

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDevHelpAndArgumentErrorsDoNoIO(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "missing.json")
	for _, h := range []string{"-h", "--help"} {
		var out bytes.Buffer
		if err := runDev(context.Background(), []string{"--config", config, h}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, word := range []string{"--dry-run", "--allow-hosted", "--quiet", "49152", "FinancialProtocol", "required", "447", "unknown", "Unknown", "correct", "ParentConfig", "AgentRawMaxUSD", "AgentDrillMaxUSD", "16384", "6 decisions", "bootstrap", "JudgeOnly", "saved finals", "StaticJudgeReport"} {
			if !strings.Contains(out.String(), word) {
				t.Errorf("help missing %s", word)
			}
		}
		var routed bytes.Buffer
		if err := run(context.Background(), []string{"dev", h}, &routed); err != nil || routed.String() != out.String() {
			t.Fatalf("help routing %v", err)
		}
	}
	for _, args := range [][]string{{}, {"--bogus"}, {"--config", config, "--dry-run", "extra"}, {"--config", config}} {
		if err := runDev(context.Background(), args, io.Discard, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("help/invalid invocation wrote files: %v", err)
	}
}
