package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvaluationHelpAndMalformedInvocations(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-manifest.json")
	for _, cmd := range []string{"eval-inspect", "eval-prepare", "eval-answer", "eval-blind", "eval-score"} {
		for _, help := range []string{"-h", "--help"} {
			var out bytes.Buffer
			if err := run(context.Background(), []string{cmd, "--manifest", missing, help}, &out); err != nil {
				t.Fatal(cmd, err)
			}
			for _, want := range []string{"--manifest", "--quiet", "--allow-hosted", "--gold", "--seed", "--receipt-sha256", "must be null", "8192", "300s", "0600", "Example:", "read-only"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("%s help missing %s", cmd, want)
				}
			}
		}
		for _, args := range [][]string{{cmd}, {cmd, "--unknown", "x"}, {cmd, "--manifest", missing, "stray"}} {
			var out bytes.Buffer
			if err := run(context.Background(), args, &out); err == nil || err.Error() != usage {
				t.Errorf("bad invocation did IO or passed: %v: %v", args, err)
			}
		}
	}
	for _, args := range [][]string{
		{"eval-answer", "--manifest", missing, "--run", dir},
		{"eval-answer", "--manifest", missing, "--run", dir, "--receipt-sha256", "bad"},
		{"eval-blind", "--manifest", missing, "--run", dir, "--gold", "g", "--seed", "s", "--out", "o"},
	} {
		var out bytes.Buffer
		if err := run(context.Background(), args, &out); err == nil || err.Error() != usage {
			t.Fatal("missing/invalid receipt read inputs", err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("help mutated files", err)
	}
}
