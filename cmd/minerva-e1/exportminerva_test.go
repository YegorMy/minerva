package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportMinervaHelpAndStrayArgs(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"-h", "--help"} {
		var out bytes.Buffer
		if err := run(context.Background(), []string{"export-minerva", f}, &out); err != nil {
			t.Fatal(err)
		}
		for _, w := range []string{"--data", "--conversations", "--segment-bytes", "Privacy", "segmentation/1", "counts and hashes"} {
			if !strings.Contains(out.String(), w) {
				t.Errorf("help lacks %q", w)
			}
		}
	}
	list := filepath.Join(dir, "list.json")
	if err := os.WriteFile(list, []byte(`["x"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	base := []string{"export-minerva", "--data", dir, "--conversations", list, "--out", out, "--snapshot-id", "s"}
	var buf bytes.Buffer
	for _, args := range [][]string{
		append(append([]string{}, base...), "stray"),
		append(append([]string{}, base...), "--bogus"),
		append(append([]string{}, base...), "--segment-bytes", "0"),
		{"export-minerva", "--data", dir},
	} {
		if err := run(context.Background(), args, &buf); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("output created for rejected arguments")
	}
	if buf.Len() != 0 {
		t.Fatal("rejected command printed output")
	}
	// bad list content is an error, not an export
	if err := os.WriteFile(list, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), base, &buf); err == nil {
		t.Fatal("bad list accepted")
	}
}
