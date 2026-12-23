package rundb_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
)

func TestWithTxAtomicWritesAndReadonlyExport(t *testing.T) {
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.EnsureRun(rundb.RunSpec{Scope: "s", Kind: "answer", CallsCap: 1, MaxAttempts: 1, Billing: rundb.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := d.WithTx(func(*sql.Tx) error { called = true; return nil }); ident.CodeOf(err) != ident.CodeUsage || called {
		t.Fatalf("write without process lock: callback=%v error=%v", called, err)
	}
	if err := d.Lease("s", "operator", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := d.WithTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE test_observation(id INTEGER PRIMARY KEY); CREATE TABLE test_handle(id INTEGER PRIMARY KEY)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("second write failed")
	if err := d.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO test_observation VALUES(1)`); err != nil {
			return err
		}
		return stop
	}); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if err := d.WithTx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM test_observation`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Fatal("partial write survived rollback")
		}
		_, err := tx.Exec(`INSERT INTO test_observation VALUES(1); INSERT INTO test_handle VALUES(1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ro, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.WithTx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM test_observation o JOIN test_handle h ON o.id=h.id`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("export saw partial commit: %d", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ro.WithTx(func(tx *sql.Tx) error { _, err := tx.Exec(`DELETE FROM test_observation`); return err }); err == nil {
		t.Fatal("readonly export wrote data")
	}
	if err := d.Unlease("s", "operator"); err != nil {
		t.Fatal(err)
	}
	if err := d.WithTx(func(*sql.Tx) error { t.Fatal("write after lock release"); return nil }); ident.CodeOf(err) != ident.CodeUsage {
		t.Fatal(err)
	}
}
