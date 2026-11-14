package rundb_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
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

func TestEvalkitFrozenRunIdentityAndRecovery(t *testing.T) {
	dir := frozenDB(t)
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, scope := range []string{"open", "closed", "anthropic"} {
		s := rundb.RunSpec{Scope: scope, Kind: "answer", PlanSHA: ident.HashBytes([]byte("baseline-plan")), AllocationID: "baseline-" + scope, StageCapPico: 1000, CallsCap: 12, Billing: rundb.BillingMetered, MaxAttempts: 2, Retry: []string{"transport"}, Extra: "synthetic-baseline"}
		if scope == "anthropic" {
			s.Funding = rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: "/synthetic/anthropic-ledger.jsonl"}
			s.Retry = nil
		}
		// EnsureRun compares serialized identity_json byte-for-byte with the frozen SQL row.
		if _, err := d.EnsureRun(s); err != nil {
			t.Fatalf("frozen %s identity drift: %v", scope, err)
		}
	}
	ex, err := d.Exposure("open")
	if err != nil || ex != (rundb.Exposure{SettledPico: 30, UnknownReservePico: 100, OpenReservePico: 100}) {
		t.Fatalf("before recovery: %+v %v", ex, err)
	}
	for _, id := range []string{"accepted", "unknown"} {
		if _, err := d.Admit(rundb.AdmitIn{TaskID: id, RunnerFP: "baseline-fp", ReservePico: 100, Now: t0}); !errors.Is(err, rundb.ErrNotDispatchable) {
			t.Fatalf("replayed %s: %v", id, err)
		}
	}
	if n, err := d.RecoverRunning(t0.Add(3 * time.Second)); err != nil || n != 1 {
		t.Fatalf("recovery %d %v", n, err)
	}
	if applied, err := d.Finish(rundb.FinishIn{AttemptID: "running/a1", ClaimSeq: 1, Status: "accepted", OutputSHA: h("late"), CostKnown: true, Now: t0}); err != nil || applied {
		t.Fatalf("late finish applied: %v %v", applied, err)
	}
	settled, err := d.Settle("open", t0.Add(4*time.Second))
	if err != nil || settled.ReleasedPico != 770 || settled.UnknownReservePico != 200 {
		t.Fatalf("settlement %+v %v", settled, err)
	}
	if err := d.Reconcile("unknown/a1", 25, t0.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	ex, err = d.Exposure("open")
	if err != nil || ex != (rundb.Exposure{SettledPico: 55, UnknownReservePico: 100}) {
		t.Fatalf("reconcile %+v %v", ex, err)
	}
	closed, err := d.Run("closed")
	if err != nil || closed.AllocationState != rundb.AllocClosed {
		t.Fatalf("closed allocation changed: %+v %v", closed, err)
	}
}
