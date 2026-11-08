package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportJSONAndErrors(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ex")
	var buf bytes.Buffer
	in := "../../experiments/e1/extract/testdata/conv-11.json"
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
