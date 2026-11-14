package rundb_test

import (
	"bytes"
	"database/sql"

	"os"
	"path/filepath"
	"testing"
)

func frozenDB(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/evalkit-8d5fdeb.sql")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "run.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(b)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFrozenFinancialArchiveKeepsHistoricalCosts(t *testing.T) {
	dir := frozenDB(t)
	before, err := os.ReadFile(filepath.Join(dir, "run.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "run.db")+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cost, unknown, open int64
	if err = db.QueryRow(`SELECT COALESCE(SUM(delta_pico),0) FROM ledger WHERE stage='open' AND attempt_id='accepted/a1'`).Scan(&cost); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT COALESCE(SUM(reserve_pico),0) FROM attempt WHERE id='unknown/a1'`).Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT COALESCE(SUM(reserve_pico),0) FROM attempt WHERE id='running/a1'`).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if cost != 30 || unknown != 100 || open != 100 {
		t.Fatalf("frozen exposure: %d %d %d", cost, unknown, open)
	}
	after, err := os.ReadFile(filepath.Join(dir, "run.db"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("archive changed", err)
	}
}
