package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/model"
)

func TestBackupRestoreRequiresJournalAndNewDestination(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	if err = s.Backup(ctx, model.Auth{Owner: true, Principal: "test-owner"}, backup); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = Restore(ctx, backup, filepath.Join(t.TempDir(), "missing-journal-dest"), ""); err == nil {
		t.Fatal("restore without current journal succeeded")
	}
	restored := filepath.Join(t.TempDir(), "restored")
	if err = Restore(ctx, backup, restored, filepath.Join(root, "deletions.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(restored, "minerva.db")); err != nil {
		t.Fatal(err)
	}
	if err = Restore(ctx, backup, restored, filepath.Join(root, "deletions.jsonl")); err == nil {
		t.Fatal("existing destination overwritten")
	}
}

func TestBackupRequiresOwnerAndRejectsCorruption(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	b, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	backup := filepath.Join(t.TempDir(), "backup")
	if err = s.Backup(ctx, model.Auth{}, backup); err == nil {
		t.Fatal("non-owner backup succeeded")
	}
	if err = s.Backup(ctx, model.Auth{Owner: true, Principal: "test-owner"}, backup); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(backup, "minerva.db"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte("tamper"))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = Restore(ctx, backup, filepath.Join(t.TempDir(), "restored"), filepath.Join(root, "deletions.jsonl")); err == nil {
		t.Fatal("corrupt backup restored")
	}
}

func TestBackupBlobAndReplayNewDeletionJournal(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "data")
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("archived source payload")
	digestBytes := sha256.Sum256(body)
	digest := hex.EncodeToString(digestBytes[:])
	space := "space-a"
	spaceHash := sha256.Sum256([]byte(space))
	ref := hex.EncodeToString(spaceHash[:]) + "/" + digest
	blobPath := filepath.Join(root, "blobs", filepath.FromSlash(ref))
	if err = os.MkdirAll(filepath.Dir(blobPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(blobPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES(?,?,?,?,?)", "artifact-a", space, digest, len(body), ref); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(base, "backup")
	auth := model.Auth{Owner: true, Principal: "test-owner"}
	if err = s.Backup(ctx, auth, backup); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(backup, "blobs", filepath.FromSlash(ref))); err != nil || string(got) != string(body) {
		t.Fatalf("backup blob %q, %v", got, err)
	}
	journal := filepath.Join(base, "current-deletions.jsonl")
	if err = os.WriteFile(journal, []byte(`{"artifact_id":"artifact-a","artifacts":["artifact-a"],"space_id":"space-a","principal":"test-owner"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(base, "restored")
	if err = Restore(ctx, backup, restored, journal); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(restored, "minerva.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var deleted int
	if err = db.QueryRow("SELECT deleted FROM artifacts WHERE id='artifact-a'").Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deletion journal not applied: deleted=%d", deleted)
	}
}
