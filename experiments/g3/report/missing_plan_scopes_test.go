package report_test

import (
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/report"
)

func TestSolCMissingAnswerPlanDoesNotHideOtherScopes(t *testing.T) {
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// Models the DB of a mixed run whose PLAN.json was lost. The scopes remain authoritative.
	for _, sc := range []string{"g3-cal-answer", judge.BudgetScope, judge.SyntheticScope} {
		s := rundb.RunSpec{Scope: sc, Kind: "judge", PlanSHA: ident.HashBytes([]byte(sc)), AllocationID: sc, CallsCap: 10, Billing: rundb.BillingSubscription, MaxAttempts: 3}
		if sc == judge.SyntheticScope {
			s.Billing, s.StageCapPico = rundb.BillingMetered, 5_000_000_000_000
			s.Funding = rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: filepath.Join(dir, "anthropic.jsonl")}
		}
		if sc == "g3-cal-answer" {
			s.Kind = "answer"
		}
		if _, err := d.EnsureRun(s); err != nil {
			t.Fatal(err)
		}
	}
	if report.IsStandaloneSynthetic(dir) {
		r, err := report.LoadSyntheticReport(dir)
		t.Fatalf("mixed run without PLAN.json misclassified as standalone: synthetic-only report scopes=%d err=%v (other scopes silently omitted)", len(r.Scopes), err)
	}
}
