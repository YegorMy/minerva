package rundb

import (
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

// Historical financial state stays on its pinned binary; neither open mode may
// initialize, upgrade, checkpoint or add sidecars to an allocation-based run.db.
func TestRetiredFinancialProtocolLeavesArchiveUntouched(t *testing.T) {
	fixture, err := os.ReadFile("../../g3/rundb/testdata/evalkit-8d5fdeb.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, writer := range []bool{false, true} {
		name := "reader"
		if writer {
			name = "writer"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, dbFile)
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(string(fixture)); err != nil {
				raw.Close()
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var db *DB
			if writer {
				db, err = Open(dir)
			} else {
				db, err = OpenReadOnly(dir)
			}
			if db != nil {
				db.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "financial protocol") {
				t.Errorf("retired protocol was not refused explicitly: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(before) != sha256.Sum256(after) {
				t.Error("opening a retired archive changed its bytes")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != dbFile {
				t.Fatalf("opening a retired archive created sidecars: %v %v", entries, err)
			}
		})
	}
}

// A current writer may have uncheckpointed rows; protocol detection must not
// mistake that current database for an archive or hide those rows from readers.
func TestLocalBudgetProtocolAcrossLiveHandles(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	spec := RunSpec{Scope: "stage", Kind: "answer", PlanSHA: ident.HashBytes([]byte("local-budget")), StageCapPico: 100, CallsCap: 2, Billing: BillingMetered, MaxAttempts: 1}
	if _, err := first.EnsureRun(spec); err != nil {
		t.Fatal(err)
	}
	for _, reader := range []bool{false, true} {
		var other *DB
		if reader {
			other, err = OpenReadOnly(dir)
		} else {
			other, err = Open(dir)
		}
		if err != nil {
			t.Fatalf("reader=%v: %v", reader, err)
		}
		row, e := other.Run(spec.Scope)
		other.Close()
		if e != nil || row.StageCapPico != 100 || row.PlanSHA != spec.PlanSHA {
			t.Fatalf("reader=%v: %+v %v", reader, row, e)
		}
	}
	var identity string
	if err := first.db.QueryRow("SELECT identity_json FROM run WHERE id=?", spec.Scope).Scan(&identity); err != nil || !strings.Contains(identity, `"FinancialProtocol":"`+FinancialProtocol+`"`) {
		t.Fatalf("local financial identity: %s %v", identity, err)
	}
}
