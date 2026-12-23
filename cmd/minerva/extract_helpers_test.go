package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/migrations"

	_ "modernc.org/sqlite"
)

// lowerUserVersion sets user_version one below the current schema (no schema change).
func lowerUserVersion(t *testing.T, data string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", migrations.Version-1)); err != nil {
		t.Fatal(err)
	}
}

// makeStore creates a real store at the current schema version and closes it.
func makeStore(t *testing.T, data string) {
	t.Helper()
	b, err := blobfs.New(filepath.Join(data, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(context.Background(), data, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
