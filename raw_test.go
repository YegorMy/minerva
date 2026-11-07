package minerva_test

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// openRaw opens a second read-write handle for inspection and fault injection.
func openRaw(t *testing.T, e *spanEnv) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(e.root, "minerva.db")}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
