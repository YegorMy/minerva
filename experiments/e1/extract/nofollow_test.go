package extract

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func relink(t *testing.T, path string) {
	t.Helper()
	real := filepath.Join(t.TempDir(), filepath.Base(path))
	if err := os.Rename(path, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, path); err != nil {
		t.Fatal(err)
	}
}

func TestFreezeRefusesSymlinks(t *testing.T) {
	for name, target := range map[string]func(e *env) string{
		"freeze file":   func(e *env) string { return e.freezePath },
		"pinned prompt": func(e *env) string { return filepath.Join(e.dir, "frozen", "prompt-A.txt") },
		"settings":      func(e *env) string { return filepath.Join(e.dir, "settings.json") },
		"price table":   func(e *env) string { return filepath.Join(e.dir, "price-table.json") },
		"pinned parent": func(e *env) string { return filepath.Join(e.dir, "frozen") },
	} {
		e := setup(t, nil)
		if _, err := LoadFreeze(e.freezePath); err != nil {
			t.Fatal(err)
		}
		relink(t, target(e))
		if _, err := LoadFreeze(e.freezePath); err == nil {
			t.Errorf("%s: symlink followed", name)
		}
	}
}

func TestExportJSONInputRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "c.json")
	b, _ := os.ReadFile("testdata/conv-11.json")
	os.WriteFile(in, b, 0o600)
	relink(t, in)
	if _, err := ExportJSON(ExportJSONOptions{InPath: in, OutDir: filepath.Join(dir, "out"), SnapshotID: "s"}); err == nil {
		t.Fatal("symlinked input followed")
	}
}

func TestRunRefusesSymlinkedRunFiles(t *testing.T) {
	for _, name := range []string{"RUN.json", "journal.jsonl"} {
		e := setup(t, nil)
		if _, err := Run(context.Background(), e.opts(&fakeBackend{fn: smart})); err != nil {
			t.Fatal(err)
		}
		relink(t, filepath.Join(e.runDir, name))
		be := &fakeBackend{fn: smart}
		if _, err := Run(context.Background(), e.opts(be)); err == nil || be.Calls() != 0 {
			t.Errorf("%s: resume accepted a symlink (err=%v)", name, err)
		}
		if _, err := Summarize(e.runDir); err == nil {
			t.Errorf("%s: summary accepted a symlink", name)
		}
	}
}
