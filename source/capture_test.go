package source

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestCaptureJSONLAndManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	content := []byte("{\"type\":\"message\"}\n")
	if err := os.WriteFile(filepath.Join(dir, "nested", "a.jsonl"), content, 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "auth.json"), []byte("private"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("ignored"), 0600)
	s, cleanup, err := Capture(context.Background(), dir, "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(s.Files) != 1 || s.Files[0].Path != filepath.Join("nested", "a.jsonl") {
		t.Fatalf("files: %+v", s.Files)
	}
	if s.Files[0].SHA256 != func() string { x := sha256.Sum256(content); return hex.EncodeToString(x[:]) }() {
		t.Fatal("digest mismatch")
	}
	b, err := os.ReadFile(filepath.Join(s.Root, s.Files[0].Path))
	if err != nil || string(b) != string(content) {
		t.Fatalf("captured bytes: %q, %v", b, err)
	}
	st, err := os.Stat(filepath.Join(s.Root, s.Files[0].Path))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %v %v", st, err)
	}
	if st := func() os.FileInfo { x, _ := os.Stat(s.Root); return x }(); st.Mode().Perm() != 0700 {
		t.Fatalf("root permissions: %v", st.Mode())
	}
	if _, err = os.Stat(filepath.Join(dir, "auth.json")); err != nil {
		t.Fatal("source changed")
	}
}

func TestCaptureRejectsSymlinkAndUnsupported(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.jsonl")
	_ = os.WriteFile(target, []byte("x"), 0600)
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	if _, _, err := Capture(context.Background(), link, "claude"); err == nil {
		t.Fatal("accepted symlink")
	}
	if _, _, err := Capture(context.Background(), target, "unknown"); err == nil {
		t.Fatal("accepted provider")
	}
	if _, _, err := Capture(context.Background(), "", "claude"); err == nil {
		t.Fatal("accepted empty path")
	}
}

func TestCaptureCancellation(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte("x"), 0600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Capture(ctx, dir, "claude"); err == nil {
		t.Fatal("expected cancellation")
	}
}

func TestCaptureSkipsNestedSymlinksWithoutFollowingTargets(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte("local regular transcript\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "private.jsonl"), []byte("must not be captured"), 0600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"linked-file.jsonl": filepath.Join(outside, "private.jsonl"),
		"linked-directory":  outside,
		"broken.jsonl":      filepath.Join(outside, "missing.jsonl"),
		"cycle":             dir,
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, cleanup, err := Capture(context.Background(), dir, "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(snapshot.Files) != 1 || snapshot.Files[0].Path != "session.jsonl" {
		t.Fatalf("followed or captured a link: %+v", snapshot.Files)
	}
	if len(snapshot.Warnings) != len(links) {
		t.Fatalf("missing skipped-entry warnings: %+v", snapshot.Warnings)
	}
	for _, warning := range snapshot.Warnings {
		if warning.Code != "skipped_symlink" || links[warning.File] == "" {
			t.Fatalf("unexpected warning: %+v", warning)
		}
		if strings.Contains(warning.Message, outside) {
			t.Fatal("warning exposed a symlink target")
		}
		if _, err := os.Lstat(filepath.Join(snapshot.Root, warning.File)); !os.IsNotExist(err) {
			t.Fatalf("skipped link exists in snapshot: %v", err)
		}
		if info, err := os.Lstat(filepath.Join(dir, warning.File)); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatal("capture modified an original symlink")
		}
	}
}

func TestCaptureOnlySymlinksExplainsEmptySelection(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.jsonl"), filepath.Join(dir, "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	_, _, err := Capture(context.Background(), dir, "claude")
	if err == nil || !strings.Contains(err.Error(), "symbolic links skipped") {
		t.Fatalf("unhelpful empty-source error: %v", err)
	}
}

func TestCopyStableBoundsGrowthDuringCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "input.jsonl"), filepath.Join(dir, "copy.jsonl")
	if err := os.WriteFile(src, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate growth after initial validation but before the reader reaches EOF.
	f, err := os.OpenFile(src, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(make([]byte, 4096))
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := copyStable(context.Background(), src, dst, before, before.Size(), false); err == nil {
		t.Fatal("accepted growth beyond initial size")
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 {
		t.Fatalf("wrote bytes beyond bounded initial size: %d", st.Size())
	}
}

func TestCaptureRejectsFileOverConfiguredLimit(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(p, []byte("larger than limit"), 0600); err != nil {
		t.Fatal(err)
	}
	old := maxCaptureBytes
	maxCaptureBytes = 4
	defer func() { maxCaptureBytes = old }()
	if _, _, err := Capture(context.Background(), p, "claude"); err == nil {
		t.Fatal("accepted over-limit file")
	}
}

func TestCaptureSQLiteIncludesWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "history.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "CREATE TABLE events (value TEXT)", "INSERT INTO events VALUES ('wal-only-record')"} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = os.Stat(dbPath + "-wal"); err != nil {
		t.Fatalf("expected WAL: %v", err)
	}
	before, _ := os.ReadFile(dbPath + "-wal")
	s, cleanup, err := Capture(context.Background(), dbPath, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var got string
	copyDB, err := sql.Open("sqlite", filepath.Join(s.Root, s.Files[0].Path))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	if err = copyDB.QueryRow("SELECT value FROM events").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "wal-only-record" {
		t.Fatalf("snapshot omitted WAL record: %q", got)
	}
	after, _ := os.ReadFile(dbPath + "-wal")
	if string(before) != string(after) {
		t.Fatal("capture modified source WAL")
	}
}

func TestCaptureSQLiteEnforcesBackupSizeLimit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "history.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "CREATE TABLE events (value BLOB)", "INSERT INTO events VALUES (zeroblob(262144))"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	mainInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	old := maxCaptureBytes
	maxCaptureBytes = mainInfo.Size() + 1
	defer func() { maxCaptureBytes = old }()
	if _, _, err := Capture(context.Background(), dbPath, "opencode"); err == nil {
		t.Fatal("accepted SQLite backup exceeding remaining budget")
	}
}

func TestCaptureOpenCodeJSONOnlyExplicitFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "export.json")
	_ = os.WriteFile(p, []byte(`{"messages":[]}`), 0600)
	if _, _, err := Capture(context.Background(), dir, "opencode"); err == nil {
		t.Fatal("directory JSON export should be ignored")
	}
	s, cleanup, err := Capture(context.Background(), p, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(s.Files) != 1 || filepath.Ext(s.Files[0].Path) != ".json" {
		t.Fatalf("files: %+v", s.Files)
	}
}

func TestCaptureChatGPTSelectsOnlyConversationFiles(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"conversations.json": "[]", "conversations-002.json": "[]", "conversations-x.json": "[]",
		"user.json": "{}", "chat.html": "<html>", "config.json": "{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, cleanup, err := Capture(context.Background(), dir, "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(s.Files) != 2 || s.Files[0].Path != "conversations-002.json" || s.Files[1].Path != "conversations.json" {
		t.Fatalf("captured: %+v", s.Files)
	}
	if _, _, err := Capture(context.Background(), filepath.Join(dir, "user.json"), "chatgpt"); err == nil {
		t.Fatal("captured unrelated explicit file")
	}
}

func TestSyncCaptureFreezesGrowingPrefixAndKeepsRelativeNames(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.Join("nested", "session.jsonl")
	p := filepath.Join(dir, rel)
	if err := os.Mkdir(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("a", 140<<10) + "\n"
	if err := os.WriteFile(p, []byte(line+"old tail"), 0600); err != nil {
		t.Fatal(err)
	}
	appended := false
	ctx := WithProgress(context.Background(), func(progress Progress) {
		if !appended && progress.Phase == Capturing && progress.BytesDone > 0 {
			appended = true
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(" completes\n"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
	s, cleanup, err := CaptureSync(ctx, dir, "codex")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !appended || len(s.Files) != 1 || s.Files[0].Path != rel {
		t.Fatalf("manifest %+v", s)
	}
	b, err := os.ReadFile(filepath.Join(s.Root, rel))
	if err != nil || string(b) != line {
		t.Fatal("captured a partial or late line", err)
	}
}

func TestSyncCaptureStopsAtSelectedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	files, _, err := SelectSync(context.Background(), path, "codex")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("two\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	snap, cleanup, err := files[0].Capture(context.Background(), files[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(snap.Files) != 1 || snap.Files[0].Size != 4 {
		t.Fatalf("snapshot exceeded selected prefix %+v", snap.Files)
	}
}
