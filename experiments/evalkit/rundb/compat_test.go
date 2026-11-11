package rundb_test

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	legacyident "aluna/minerva/experiments/g3/ident"
	legacy "aluna/minerva/experiments/g3/rundb"
)

var _ *legacy.DB = (*rundb.DB)(nil)
var _ *rundb.DB = (*legacy.DB)(nil)
var _ legacyident.SHA256 = ident.SHA256("")

func TestFrozenDatabaseAcrossImportPaths(t *testing.T) {
	b, err := os.ReadFile("../../g3/rundb/testdata/evalkit-8d5fdeb.sql")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "run.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(string(b)); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ledgers [2]bytes.Buffer
	for i, open := range []func(string) (*rundb.DB, error){legacy.OpenReadOnly, rundb.OpenReadOnly} {
		d, err := open(dir)
		if err != nil {
			t.Fatal(err)
		}
		ex, err := d.Exposure("open")
		if err != nil || ex != (rundb.Exposure{SettledPico: 30, UnknownReservePico: 100, OpenReservePico: 100}) {
			t.Fatalf("exposure %+v %v", ex, err)
		}
		if err := d.ExportLedger(&ledgers[i]); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || !bytes.Equal(ledgers[0].Bytes(), ledgers[1].Bytes()) {
		t.Fatal("read-only compatibility changed database or ledger")
	}
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Settle("open", time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	d.Close()
	old, err := legacy.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	row, err := old.Run("open")
	if err != nil || row.AllocationState != legacy.AllocClosed {
		t.Fatal("legacy reader lost new settlement", err)
	}
}

func TestErrorAndIdentityCompatibility(t *testing.T) {
	if !errors.Is(rundb.ErrNotDispatchable, legacy.ErrNotDispatchable) || !errors.Is(rundb.ErrLeaseHeld, legacy.ErrLeaseHeld) || !errors.Is(rundb.ErrFundingMismatch, legacy.ErrFundingMismatch) {
		t.Fatal("sentinels differ")
	}
	err := ident.Fail(ident.CodeIdentityDrift, "pin")
	var old *legacyident.Error
	if !errors.As(err, &old) || legacyident.CodeOf(err) != legacyident.CodeIdentityDrift {
		t.Fatal("coded errors differ")
	}
}
