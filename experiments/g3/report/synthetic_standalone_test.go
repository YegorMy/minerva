package report_test

import (
	"path/filepath"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/report"
)

func syntheticOnlyDB(t *testing.T, extra ...string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ledger := filepath.Join(dir, "anthropic.jsonl")
	s := rundb.RunSpec{Scope: judge.SyntheticScope, Kind: "judge", PlanSHA: ident.HashBytes([]byte("p")), AllocationID: "a", CallsCap: 10, Billing: rundb.BillingMetered,
		StageCapPico: 5_000_000_000_000, MaxAttempts: 3, Funding: rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: ledger}}
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatal(err)
	}
	for _, sc := range extra {
		if _, err := d.EnsureRun(rundb.RunSpec{Scope: sc, Kind: "judge", PlanSHA: ident.HashBytes([]byte(sc)), AllocationID: sc, CallsCap: 10, Billing: rundb.BillingSubscription, MaxAttempts: 3}); err != nil {
			t.Fatal(err)
		}
	}
	return dir, ledger
}

// E2: standalone means the database holds the synthetic scope and nothing else.
func TestStandaloneRoutingNeedsAnOnlySyntheticScope(t *testing.T) {
	only, _ := syntheticOnlyDB(t)
	if !report.IsStandaloneSynthetic(only) {
		t.Fatal("a synthetic-only run was not recognised")
	}
	if r, err := report.LoadSyntheticReport(only); err != nil || len(r.Scopes) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	mixed, ledger := syntheticOnlyDB(t, judge.BudgetScope)
	if report.IsStandaloneSynthetic(mixed) {
		t.Fatal("a mixed run was routed as standalone")
	}
	// the other entry points refuse too, and nothing is closed or written
	if _, err := report.LoadSyntheticReport(mixed); err == nil {
		t.Fatal("synthetic report of a mixed run")
	}
	if _, err := report.SettleSynthetic(mixed, ledger, time.Now(), func() ([]byte, error) { return []byte("x"), nil }); err == nil {
		t.Fatal("synthetic settlement of a mixed run")
	}
	d, _ := rundb.OpenReadOnly(mixed)
	defer d.Close()
	if row, _ := d.Run(judge.SyntheticScope); row.AllocationState != rundb.AllocOpen {
		t.Fatal("a refused settlement closed the allocation")
	}
	// an empty directory is not a standalone run either
	if report.IsStandaloneSynthetic(t.TempDir()) {
		t.Fatal("empty directory")
	}
}
