package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/migrations"
)

// Older-schema fixtures synthesized from a current store also remove 019.
const withoutEvidenceReuse = `DROP INDEX index_documents_embedding_input;
ALTER TABLE index_documents DROP COLUMN embedding_input_sha256;
ALTER TABLE generations DROP COLUMN embedding_input_policy;
ALTER TABLE generations DROP COLUMN manifest_sha256;
`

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

func TestUpgradeVersionTwoAddsContextsAndKeepsData(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations.Ordered[:2] {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','private','fixture','local','original','retained','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		blobs, err := blobfs.New(filepath.Join(root, "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		s, err := Open(ctx, root, blobs)
		if err != nil {
			t.Fatal(err)
		}
		var version, roots, convs int
		var title, leaf string
		if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
			t.Fatalf("version=%d err=%v", version, err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT title,active_leaf_event_id,(SELECT count(*) FROM contexts WHERE kind='root'),(SELECT count(*) FROM contexts WHERE kind='conversation') FROM conversations`).Scan(&title, &leaf, &roots, &convs); err != nil {
			t.Fatal(err)
		}
		if title != "retained" || leaf != "" || roots != 1 || convs != 1 {
			t.Fatalf("round %d: title=%q leaf=%q roots=%d convs=%d", round, title, leaf, roots, convs)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
