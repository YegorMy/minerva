package minerva_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

type syncEmbedder struct {
	*fake.Embedder
	calls int
}

func (e *syncEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	e.calls++
	return e.Embedder.Embed(ctx, kind, texts)
}

func TestSyncCompleteLinesAcrossRestartAndReplacement(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	file := filepath.Join(dir, "session.jsonl")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := open(t, root)
	once := func(status string) model.ImportReceipt {
		t.Helper()
		r, err := s.SyncOnce(context.Background(), owner, "claude", "test-laptop", "personal", dir)
		if err != nil || r.Status != status {
			t.Fatalf("wanted %s, got %+v: %v", status, r, err)
		}
		return r
	}
	first := message("a", "", "user", "firstsignal")
	second := message("b", "a", "user", "secondsignal")
	write(first[:10])
	once("empty")
	write(first + "\r\n" + second[:10])
	if r := once("completed"); r.Created != 1 {
		t.Fatalf("first prefix %+v", r)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	emb := &syncEmbedder{Embedder: fake.New()}
	s, err := minerva.Open(context.Background(), root, minerva.WithEmbedder(emb))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer func() {
		if emb.calls != 0 {
			t.Fatalf("sync made %d embedding calls", emb.calls)
		}
	}()
	write(first + "\r\n" + second)
	if r := once("unchanged"); r.RunID != "" {
		t.Fatal("unchanged input created an import")
	}
	if got := search(t, s, "personal", "secondsignal"); len(got.Results) != 0 {
		t.Fatal("unfinished line exposed")
	}
	write(first + "\r\n" + second + "\n")
	if r := once("completed"); r.Created != 1 || r.Unchanged != 0 || r.Files.Appended != 1 {
		t.Fatalf("appended prefix %+v", r)
	}
	if got := search(t, s, "personal", "secondsignal"); len(got.Results) != 1 {
		t.Fatal("completed line missing or duplicated")
	}
	// Replacing the same file with a previous digest must restore the current revision.
	replacement := transcript(t, message("a", "", "user", "changedsignal"))
	if err := os.Rename(replacement, file); err != nil {
		t.Fatal(err)
	}
	if r := once("completed"); r.Revised != 1 {
		t.Fatalf("replacement %+v", r)
	}
	write(first + "\r\n" + second + "\n")
	if r := once("completed"); r.Revised != 1 {
		t.Fatalf("old content did not restore the current revision: %+v", r)
	}
	once("unchanged")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	once("empty")
	if got := search(t, s, "personal", "firstsignal"); len(got.Results) != 1 || got.Results[0].Ref.Revision != 3 {
		t.Fatalf("missing source history %+v", got)
	}
}

func TestSyncInterruptedBatchLeavesPreviousFingerprintAndFTS(t *testing.T) {
	root := t.TempDir()
	first := message("first", "", "user", "previoussignal")
	file := transcript(t, first)
	s := open(t, root)
	syncFile := func(ctx context.Context) (model.ImportReceipt, error) {
		return s.SyncOnce(ctx, owner, "claude", "test-laptop", "p", file)
	}
	if _, err := syncFile(context.Background()); err != nil {
		t.Fatal(err)
	}
	readCursor := func() string {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var value string
		if err = db.QueryRow("SELECT hex(cursor) FROM sync_jsonl_cursors").Scan(&value); err != nil || value == "" {
			t.Fatalf("missing cursor: %v", err)
		}
		return value
	}
	beforeCursor := readCursor()
	var lines strings.Builder
	fmt.Fprintln(&lines, first)
	for i := range 130 {
		fmt.Fprintln(&lines, message(fmt.Sprint(i), "first", "assistant", "batchsignal"))
	}
	write := func() {
		t.Helper()
		if err := os.WriteFile(file, []byte(lines.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = source.WithProgress(ctx, func(p source.Progress) {
		if p.Phase == source.Importing && p.Records > 0 {
			cancel()
		}
	})
	if _, err := syncFile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel after first batch: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if after := readCursor(); after != beforeCursor {
		t.Fatal("interrupted import advanced durable cursor")
	}
	blobs, err := filepath.Glob(filepath.Join(root, "blobs", "*", "*"))
	if err != nil || len(blobs) != 1 {
		t.Fatalf("interrupted batch persisted new raw blobs: %d (%v)", len(blobs), err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	err = db.QueryRow("SELECT count(*) FROM import_runs WHERE status IN ('running','failed')").Scan(&n)
	db.Close()
	if err != nil || n != 0 {
		t.Fatalf("interrupted sync left blocking import runs: %d (%v)", n, err)
	}
	s = open(t, root)
	if len(search(t, s, "p", "batchsignal").Results) != 0 || len(search(t, s, "p", "previoussignal").Results) != 1 {
		t.Fatal("partial transaction exposed")
	}
	fmt.Fprintln(&lines, message("last", "first", "assistant", "newarrival"))
	write()
	r, err := syncFile(context.Background())
	if err != nil || r.Created != 131 || r.Unchanged != 0 || r.Files.Appended != 1 {
		t.Fatalf("replay %+v: %v", r, err)
	}
	if len(search(t, s, "p", "newarrival").Results) != 1 {
		t.Fatal("new arrival missing")
	}
}

func TestSyncOpenCodeWALOnlyCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE session(id TEXT,parent_id TEXT,title TEXT,time_created INTEGER);
CREATE TABLE message(id TEXT,session_id TEXT,time_created INTEGER,data TEXT);
CREATE TABLE part(id TEXT,message_id TEXT,session_id TEXT,data TEXT);
INSERT INTO session VALUES('s','','Synthetic',1);`); err != nil {
		t.Fatal(err)
	}
	s := open(t, t.TempDir())
	once := func(status string) model.ImportReceipt {
		t.Helper()
		r, err := s.SyncOnce(context.Background(), owner, "opencode", "test-laptop", "p", path)
		if err != nil || r.Status != status {
			t.Fatalf("expected %s, got %+v: %v", status, r, err)
		}
		return r
	}
	once("completed")
	once("unchanged")
	if _, err := db.Exec(`BEGIN; INSERT INTO message VALUES('m','s',2,'{"role":"user"}');
 INSERT INTO part VALUES('p','m','s','{"type":"text","text":"walsignal"}'); COMMIT;`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if r := once("completed"); r.Created != 1 {
		t.Fatalf("WAL receipt %+v", r)
	}
	once("unchanged")
	if got := search(t, s, "p", "walsignal"); len(got.Results) != 1 {
		t.Fatalf("WAL record missing: %+v", got)
	}
}
