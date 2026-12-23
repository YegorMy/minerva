package minerva_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestSyncTreeSkipsFilesBeforeCaptureAndRetriesFailures(t *testing.T) {
	root, tree := t.TempDir(), t.TempDir()
	s := open(t, root)
	bad := filepath.Join(tree, "a.jsonl")
	good := filepath.Join(tree, "b.jsonl")
	write := func(path, line string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(bad, "bad")
	write(good, message("b", "", "user", "stable"))
	var copied []string
	ctx := source.WithProgress(context.Background(), func(p source.Progress) {
		if p.Phase == source.Capturing && p.File != "" {
			copied = append(copied, p.File)
		}
	})
	syncTree := func() (model.ImportReceipt, error) {
		copied = nil
		return s.SyncOnce(ctx, owner, "claude", "mac", "s", tree)
	}
	r, err := syncTree()
	if err == nil || r.Status != "partial" || r.Files.Failed != 1 || r.Files.Imported != 1 || len(search(t, s, "s", "stable").Results) != 1 {
		t.Fatalf("partial sync %+v %v", r, err)
	}
	write(bad, message("a", "", "user", "repaired"))
	r, err = syncTree()
	if err != nil || r.Created != 1 || r.Files.Skipped != 1 || r.Files.Verified != 1 || r.Files.Imported != 1 {
		t.Fatalf("selective retry %+v %v", r, err)
	}
	r, err = syncTree()
	if err != nil || r.Status != "unchanged" || r.Files.Skipped != 2 || len(copied) != 0 {
		t.Fatalf("empty pass opened inputs %+v %v", r, err)
	}
	// Same inode, size and mtime can conceal a rewrite until the periodic hash.
	st, err := os.Stat(good)
	if err != nil {
		t.Fatal(err)
	}
	write(good, message("b", "", "user", "edited"))
	if err := os.Chtimes(good, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE sync_file_checks SET verified_at=0 WHERE relative_name='b.jsonl'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s = open(t, root)
	r, err = syncTree()
	if err != nil || r.Revised != 1 || r.Files.Verified != 1 || r.Files.Skipped != 1 || len(search(t, s, "s", "edited").Results) != 1 {
		t.Fatalf("periodic verification %+v %v", r, err)
	}
}

func TestSyncCodexRetainsEnrolledLabelWhenSelectingTree(t *testing.T) {
	tree := t.TempDir()
	dir := filepath.Join(tree, "nested")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout.jsonl")
	meta := "{\"type\":\"session_meta\",\"payload\":{\"id\":\"s\"}}\n"
	row := func(text string) string {
		return "{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"" + text + "\"}]}}\n"
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(meta + row("original"))
	s := open(t, t.TempDir())
	ctx := context.Background()
	if r, err := s.ImportPath(ctx, owner, "codex", "mac", "s", path); err != nil || r.Created != 2 || r.Warnings != 0 {
		t.Fatalf("legacy file import %+v %v", r, err)
	}
	if r, err := s.SyncOnce(ctx, owner, "codex", "mac", "s", path); err != nil || r.Created != 0 || r.Unchanged != 2 {
		t.Fatalf("enrollment %+v %v", r, err)
	}
	write(meta + row("original") + row("appended"))
	r, err := s.SyncOnce(ctx, owner, "codex", "mac", "s", tree)
	if err != nil || r.Created != 1 || r.Revised != 0 || r.Unchanged != 0 || r.Files.Appended != 1 || len(search(t, s, "s", "original").Results) != 1 {
		t.Fatalf("logical label changed %+v %v", r, err)
	}
}

func TestPollImportsCompletePrefixAndVerifyFindsSilentRewrite(t *testing.T) {
	tree := t.TempDir()
	s := open(t, t.TempDir())
	p := filepath.Join(tree, "small.jsonl")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(message(filepath.Base(path), "", "user", text)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(p, "before")
	large := filepath.Join(tree, "large.jsonl")
	write(large, "unread")
	if err := os.Truncate(large, (100<<20)+4096); err != nil {
		t.Fatal(err)
	}
	run := func(mode model.SyncMode, path string) model.ImportReceipt {
		t.Helper()
		r, err := s.SyncOnceMode(context.Background(), owner, "claude", "mac", "s", path, mode)
		if err != nil {
			t.Fatalf("sync %s: %v", mode, err)
		}
		return r
	}
	if r := run(model.SyncPoll, tree); r.Created != 2 || r.Revised != 0 || r.Files.CatchingUp != 1 || r.Files.Verified != 2 {
		t.Fatalf("poll %+v", r)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	write(p, "change")
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if r := run(model.SyncPoll, tree); r.Status != "deferred" || r.Files.Skipped != 1 || r.Files.Deferred != 1 || r.Files.Verified != 0 {
		t.Fatalf("second poll %+v", r)
	}
	if r := run(model.SyncVerify, p); r.Revised != 1 || r.Files.Verified != 1 {
		t.Fatalf("verified rewrite %+v", r)
	}
	// The poll did not mark the deferred bytes imported. A later complete file is eligible.
	write(large, "manual")
	if r := run(model.SyncManual, large); r.Files.Imported != 1 || r.Files.Deferred != 0 {
		t.Fatalf("manual catch-up %+v", r)
	}
}
