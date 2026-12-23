package report_test

import (
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/report"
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
	s := rundb.RunSpec{Scope: judge.SyntheticScope, Kind: "judge", PlanSHA: ident.HashBytes([]byte("p")), CallsCap: 10, Billing: rundb.BillingMetered,
		StageCapPico: 5_000_000_000_000, MaxAttempts: 3}
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatal(err)
	}
	for _, sc := range extra {
		if _, err := d.EnsureRun(rundb.RunSpec{Scope: sc, Kind: "judge", PlanSHA: ident.HashBytes([]byte(sc)), CallsCap: 10, Billing: rundb.BillingSubscription, MaxAttempts: 3}); err != nil {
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
	mixed, _ := syntheticOnlyDB(t, judge.BudgetScope)
	if report.IsStandaloneSynthetic(mixed) {
		t.Fatal("a mixed run was routed as standalone")
	}
	// The explicit synthetic report refuses mixed scopes too.
	if _, err := report.LoadSyntheticReport(mixed); err == nil {
		t.Fatal("synthetic report of a mixed run")
	}
	// an empty directory is not a standalone run either
	if report.IsStandaloneSynthetic(t.TempDir()) {
		t.Fatal("empty directory")
	}
}
