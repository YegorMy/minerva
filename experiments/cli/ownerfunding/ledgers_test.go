package ownerfunding

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/rundb"
)

func (x *fixture) openIn(ledger string, delta int64) {
	x.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.data, "minerva.db"))
	if err != nil {
		x.t.Fatal(err)
	}
	defer db.Close()
	x.attempts++
	_, err = db.Exec(`INSERT INTO extraction_ledger(ledger_id,job_id,attempt_id,kind,d_open_pico,at) VALUES(?,?,?,?,?,?)`,
		ledger, "job", fmt.Sprintf("open-%d", x.attempts), "reserve", delta, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		x.t.Fatal(err)
	}
}

func TestTwoFortyDollarLedgersSettleIndependentlyAfterOldReserveDrops(t *testing.T) {
	x := newFixture(t)
	a, b := x.runDir("a"), x.runDir("b")
	if _, err := x.run("allocate", "a", a, "--cap-usd", "40"); err != nil {
		t.Fatal(err)
	}
	x.spendIn("A", "owner", usd, 0)
	x.openIn("A", 33*usd)
	if m, err := x.run("allocate", "b", b, "--cap-usd", "40", "--product-ledger", "B"); err != nil || m["funding_remaining_usd"] != "20" {
		t.Fatalf("topup %v %v", m, err)
	}
	// B's zero baseline excludes A's open reserves. Their later release cannot make B negative.
	x.openIn("A", -33*usd)
	x.spendIn("A", "owner", usd/2, 0)
	x.spendIn("B", "owner", 2*usd, usd/2)
	x.openIn("B", usd)
	for _, args := range [][]string{
		{"allocate", "b", b, "--cap-usd", "40", "--product-ledger", "A"},
		{"settle", "b", b, "--product-ledger", "A"},
		{"status", "b", b, "--product-ledger", "A"},
	} {
		if _, err := x.run(args[0], args[1], args[2], args[3:]...); err == nil {
			t.Fatal("ledger selector drift accepted")
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := x.run("settle", "a", a, "--product-ledger", "A"); err != nil {
			t.Fatal(err)
		}
		if _, err := x.run("settle", "b", b); err != nil {
			t.Fatal(err)
		} // B selector restored from frozen run
	}
	rows := x.lines("settlement")
	if len(rows) != 2 || rows[0]["usd"] != "1.5" || rows[1]["usd"] != "2" || rows[1]["open_reserve_usd"] != "1" || rows[1]["unknown_reserve_usd"] != "0.5" {
		t.Fatalf("double/missing charge: %v", rows)
	}
	if n, err := rundb.CommittedPico(x.ledger); err != nil || n != 5*usd {
		t.Fatalf("funded exposure %d %v", n, err)
	}
	if _, err := x.run("settle", "a", a); err == nil {
		t.Fatal("cached scoped settlement replayed as whole-space")
	}
}

func TestScopedFundingRejectsNonzeroLegacyBaselineAndWrongSpace(t *testing.T) {
	x := newFixture(t)
	x.spendIn("prior", "owner", usd, 0)
	if _, err := x.run("allocate", "legacy", x.runDir("legacy"), "--cap-usd", "40"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.run("settle", "legacy", x.runDir("legacy"), "--product-ledger", "prior"); err == nil {
		t.Fatal("reinterpreted a nonzero baseline")
	}
	if _, err := x.run("allocate", "late", x.runDir("late"), "--cap-usd", "40", "--product-ledger", "prior"); err == nil {
		t.Fatal("excluded already-paid work")
	}
	x.spendIn("foreign", "elsewhere", usd, 0)
	if _, err := x.run("allocate", "foreign", x.runDir("foreign"), "--cap-usd", "40", "--product-ledger", "foreign"); err == nil {
		t.Fatal("wrong-space ledger counted")
	}
	if len(x.lines("allocation")) != 1 || len(x.lines("settlement")) != 0 {
		t.Fatal("refusal wrote money")
	}
}

func TestScopedFundingCanReleaseUnusedAllocationBeforeFirstJob(t *testing.T) {
	x := newFixture(t)
	if _, err := x.run("allocate", "b", x.runDir("b"), "--cap-usd", "40", "--product-ledger", "B"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := x.run("settle", "b", x.runDir("b")); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := rundb.CommittedPico(x.ledger); err != nil || n != 0 || len(x.lines("settlement")) != 1 {
		t.Fatalf("unused rollback %d %v", n, err)
	}
	if _, err := x.run("allocate", "legacy", x.runDir("legacy"), "--cap-usd", "40"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.run("settle", "legacy", x.runDir("legacy"), "--product-ledger", "missing"); err == nil {
		t.Fatal("legacy override silently selected a missing ledger")
	}
}
