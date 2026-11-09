package projection

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/url"
	"testing"
)

func sha256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// mustOpenRW opens a COPY of a store for the test to mutate rows directly.
func mustOpenRW(t testing.TB, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	return db
}
