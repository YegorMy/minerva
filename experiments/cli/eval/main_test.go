package eval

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
		{"real-help", []string{"--retrieval", "--profile", "B3-voyage", "--embedding-config", "absent", "--help"}, 0},
		{"real-short-help", []string{"--retrieval", "--profile", "B3-bge", "-h"}, 0},
		{"real-missing-config", []string{"--retrieval", "--profile", "B3-voyage"}, 2},
		{"config-without-retrieval", []string{"--embedding-config", "absent"}, 2},
		{"strategy-without-retrieval", []string{"--profile", "B3-contract", "--strategy", "dense-only-v1"}, 2},
		{"strategy-with-B1", []string{"--retrieval", "--profile", "B1", "--strategy", "dense-only-v1"}, 2},
		{"auto-B1", []string{"--retrieval", "--profile", "B1", "--strategy", "auto-v1"}, 2},
		{"auto-B3", []string{"--retrieval", "--profile", "B3-contract", "--strategy", "auto-v1"}, 2},
		{"auto-real", []string{"--retrieval", "--profile", "B3-voyage", "--strategy", "auto-v1", "--embedding-config", "absent", "--chunks", "absent"}, 2},
		{"auto-help", []string{"--strategy", "auto-v1", "--help"}, 0},
		{"auto-short-help", []string{"--strategy", "auto-v1", "-h"}, 0},
		{"id-priority-with-B1", []string{"--retrieval", "--profile", "B1", "--strategy", "dense-identifier-priority-v1"}, 2},
		{"id-priority-help", []string{"--strategy", "dense-identifier-priority-v1", "--help"}, 0},
		{"id-priority-short-help", []string{"--strategy", "dense-identifier-priority-v1", "-h"}, 0},
		{"unknown-strategy", []string{"--retrieval", "--profile", "B3-contract", "--strategy", "private-secret-value"}, 2},
		{"strategy-help", []string{"--strategy", "dense-only-v1", "--help"}, 0},
		{"strategy-short-help", []string{"--strategy", "dense-only-v1", "-h"}, 0},
		{"rerank-help", []string{"--strategy", "rerank-v1", "--reranker-config", "absent", "--help"}, 0},
		{"rerank-short-help", []string{"--strategy", "dense-rerank-v1", "--reranker-config", "absent", "-h"}, 0},
		{"qwen-help", []string{"--profile", "B3-qwen", "--embedding-config", "absent", "--help"}, 0},
		{"qwen-short-help", []string{"--profile", "B3-qwen", "-h"}, 0},
		{"rerank-with-B1", []string{"--retrieval", "--profile", "B1", "--strategy", "rerank-v1"}, 2},
		{"reranker-on-contract", []string{"--retrieval", "--profile", "B3-contract", "--strategy", "rerank-v1", "--reranker-config", "absent"}, 2},
		{"reranker-unselected", []string{"--retrieval", "--profile", "B3-voyage", "--strategy", "dense-only-v1", "--embedding-config", "absent", "--chunks", "absent", "--reranker-config", "absent"}, 2},
		{"reranker-missing", []string{"--retrieval", "--profile", "B3-voyage", "--strategy", "rerank-v1", "--embedding-config", "absent", "--chunks", "absent"}, 2},
		{"unknown", []string{"--private-secret-value"}, 2}, {"missing", nil, 2},
		{"profile", []string{"--profile", "private-secret-value"}, 2},
		{"empty-profile", []string{"--profile", ""}, 2},
		{"help-profile", []string{"--profile", "private-secret-value", "--help"}, 0},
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
			if tc.code == 0 && (!strings.Contains(out.String(), "16 MiB") || !strings.Contains(out.String(), "--silent") || !strings.Contains(out.String(), "B3-contract") || !strings.Contains(out.String(), "--chunks") || !strings.Contains(out.String(), "--embedding-config") || !strings.Contains(out.String(), "--strategy") || !strings.Contains(out.String(), "no lexical fallback")) {
				t.Fatal("incomplete help")
			}
			if strings.Contains(stderr.String(), "private-secret-value") {
				t.Fatal("error echoed an argument")
			}
			if strings.HasPrefix(tc.name, "auto-") && tc.code != 0 && !strings.Contains(stderr.String(), "unsupported strategy") {
				t.Fatal("auto reached suite/config reads", stderr.String())
			}
			if tc.code == 0 && !strings.Contains(out.String(), "auto-v1 is refused") {
				t.Fatal("help omitted fixed evaluation strategy policy")
			}
			if tc.code == 0 && (!strings.Contains(out.String(), "--reranker-config") || !strings.Contains(out.String(), "B3-qwen") || !strings.Contains(out.String(), "canonical candidate text")) {
				t.Fatal("help omitted reranker/Qwen policy")
			}
			if tc.code == 0 && (!strings.Contains(out.String(), "normalized=false") || !strings.Contains(out.String(), "error_reason")) {
				t.Fatal("help omitted Qwen norm or setup diagnostics")
			}
		})
	}
}

func TestSyntheticCLIReportAndSilentJSON(t *testing.T) {
	for _, profile := range []string{"B0", "B1", "B3-contract"} {
		t.Run(profile, func(t *testing.T) { testSyntheticCLIReport(t, profile) })
	}
}

func testSyntheticCLIReport(t *testing.T, profile string) {
	output := filepath.Join(t.TempDir(), "report")
	var out, stderr bytes.Buffer
	args := []string{"--suite", "../../../testdata/eval/m0a/manifest.json", "--output", output, "--silent", "--revision", "test", "--profile", profile}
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
