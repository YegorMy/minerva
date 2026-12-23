package report_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/report"
)

func TestMissingAnswerPlanDoesNotHideOtherScopes(t *testing.T) {
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// Models the DB of a mixed run whose PLAN.json was lost. The scopes remain authoritative.
	for _, sc := range []string{"g3-cal-answer", judge.BudgetScope, judge.SyntheticScope} {
		s := rundb.RunSpec{Scope: sc, Kind: "judge", PlanSHA: ident.HashBytes([]byte(sc)), CallsCap: 10, Billing: rundb.BillingSubscription, MaxAttempts: 3}
		if sc == judge.SyntheticScope {
			s.Billing, s.StageCapPico = rundb.BillingMetered, 5_000_000_000_000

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
