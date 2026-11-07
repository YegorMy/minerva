package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpAndInvalidInvocationWithoutSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"--help"}, 0}, {"short", []string{"-h"}, 0},
		{"unknown", []string{"--private-secret-value"}, 2}, {"missing", nil, 2},
		{"malformed", []string{"--silent=bad"}, 2}, {"positional", []string{"extra"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "report")
			args := append([]string{"--suite", filepath.Join(dir, "absent.json"), "--output", output}, tc.args...)
			if tc.name == "missing" {
				args = nil
			}
			var out, stderr bytes.Buffer
			if code := run(context.Background(), args, &out, &stderr); code != tc.code {
				t.Fatalf("code=%d: %s", code, stderr.String())
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("help or invalid invocation mutated files")
			}
			if tc.code == 0 && (!strings.Contains(out.String(), "16 MiB") || !strings.Contains(out.String(), "--silent")) {
				t.Fatal("incomplete help")
			}
			if strings.Contains(stderr.String(), "private-secret-value") {
				t.Fatal("error echoed an argument")
			}
		})
	}
}

func TestSyntheticCLIReportAndSilentJSON(t *testing.T) {
	output := filepath.Join(t.TempDir(), "report")
	var out, stderr bytes.Buffer
	args := []string{"--suite", "../../testdata/eval/m0a/manifest.json", "--output", output, "--silent", "--revision", "test"}
	if code := run(context.Background(), args, &out, &stderr); code != 0 {
		t.Fatalf("code=%d: %s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatal("silent mode emitted progress")
	}
	var summary struct {
		Cases          int
		ContractFailed bool `json:"contract_failed"`
	}
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil || summary.Cases != 12 || summary.ContractFailed {
		t.Fatalf("bad stdout: %s", out.String())
	}
	before, err := os.ReadFile(filepath.Join(output, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if code := run(context.Background(), args, &out, &stderr); code != 2 {
		t.Fatal("existing output accepted")
	}
	after, err := os.ReadFile(filepath.Join(output, "manifest.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("existing output altered")
	}
}
