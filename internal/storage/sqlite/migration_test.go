package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/migrations"
)

func TestUpgradeVersionOnePreservesCanonicalRows(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','private','fixture','local','original','retained','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
		t.Fatalf("migration version=%d err=%v", version, err)
	}
	var title string
	if err := s.db.QueryRowContext(ctx, "SELECT title FROM conversations WHERE id='conv'").Scan(&title); err != nil || title != "retained" {
		t.Fatalf("lost canonical row: %q %v", title, err)
	}
}
