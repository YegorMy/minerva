package e1

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportJSONAndErrors(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ex")
	var buf bytes.Buffer
	in := "../../../experiments/e1/extract/testdata/conv-11.json"
	if err := run(context.Background(), []string{"export-json", "--in", in, "--out", out, "--snapshot-id", "s1"}, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"segments": 1`) {
		t.Fatal(buf.String())
	}
	// non-empty output directory is refused
	if err := run(context.Background(), []string{"export-json", "--in", in, "--out", out, "--snapshot-id", "s1"}, &buf); err == nil {
		t.Fatal("overwrote an export")
	}
	for _, args := range [][]string{nil, {"bogus"}, {"extract"}, {"summary"}, {"export-json", "--in", in}} {
		if err := run(context.Background(), args, &buf); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if err := run(context.Background(), []string{"summary", "--run", t.TempDir()}, &buf); err == nil {
		t.Fatal("summary of an empty directory accepted")
	}
}

func TestHelpIsReadOnlyAndDocumented(t *testing.T) {
	dir := t.TempDir()
	cases := map[string][]string{
		"root":        nil,
		"export-json": {"export-json"},
		"extract":     {"extract"},
		"summary":     {"summary"},
	}
	want := map[string][]string{
		"root":        {"export-json", "extract", "summary", "Privacy"},
		"export-json": {"--in", "--out", "--snapshot-id", "0600"},
		"extract":     {"--allow-hosted", "--retry-nonretryable", "e1-local-budget/1", "work.db", "independent caps", "10s, 30s, 90s", "No record text"},
		"summary":     {"--run", "read-only", "no\nrecord text"},
	}
	for name, base := range cases {
		for _, flag := range []string{"-h", "--help"} {
			var out bytes.Buffer
			args := append(append([]string{}, base...), flag)
			if err := run(context.Background(), args, &out); err != nil || out.Len() == 0 {
				t.Errorf("%s %s: err=%v bytes=%d", name, flag, err, out.Len())
			}
			for _, w := range want[name] {
				if !strings.Contains(strings.ReplaceAll(out.String(), "  ", " "), w) && !strings.Contains(out.String(), w) {
					t.Errorf("%s help lacks %q", name, w)
				}
			}
		}
	}
	// help together with other flags still only prints help; nothing is created
	var out bytes.Buffer
	if err := run(context.Background(), []string{"export-json", "--out", filepath.Join(dir, "x"), "--help"}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); err == nil {
		t.Fatal("help created files")
	}
}

func TestPositionalArgsRejectedBeforeIO(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "ex")
	in := "../../../experiments/e1/extract/testdata/conv-11.json"
	var buf bytes.Buffer
	for _, args := range [][]string{
		{"export-json", "--in", in, "--out", out, "--snapshot-id", "s", "stray"},
		{"summary", "--run", dir, "stray"},
		{"extract", "--export", dir, "--run", dir, "--freeze", "f", "--arm", "A", "stray"},
	} {
		if err := run(context.Background(), args, &buf); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("export written despite a stray argument")
	}
}
