package report_test

import (
	"testing"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/report"
	"aluna/minerva/experiments/g3/rundb"
)

// A standalone synthetic run is recognised by exactly one known synthetic scope (the legacy one
// or the r2 round); two synthetic scopes or a foreign scope are never a synthetic report.

func runSpecFor(scope string) rundb.RunSpec {
	return rundb.RunSpec{Scope: scope, Kind: "judge", PlanSHA: ident.HashBytes([]byte("plan")), AllocationID: "alloc-" + scope, StageCapPico: 1, CallsCap: 10,
		Billing: rundb.BillingSubscription, MaxAttempts: 3, Retry: []string{"transport"}}
}

func dirWith(t *testing.T, scopes ...string) string {
	t.Helper()
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, s := range scopes {
		if _, err := d.EnsureRun(runSpecFor(s)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestStandaloneSyntheticIsExactlyOneKnownSyntheticScope(t *testing.T) {
	for name, c := range map[string]struct {
		scopes []string
		want   bool
	}{
		"legacy scope":            {[]string{"g3-cal-judge-synth"}, true},
		"r2 scope":                {[]string{"g3-cal-judge-synth-r2"}, true},
		"both synthetic scopes":   {[]string{"g3-cal-judge-synth", "g3-cal-judge-synth-r2"}, false},
		"r2 plus a foreign scope": {[]string{"g3-cal-judge-synth-r2", "g3-cal-judge"}, false},
		"unknown synthetic name":  {[]string{"g3-cal-judge-synth-r3"}, false},
		"empty":                   {nil, false},
	} {
		dir := dirWith(t, c.scopes...)
		if got := report.IsStandaloneSynthetic(dir); got != c.want {
			t.Errorf("%s: IsStandaloneSynthetic = %v", name, got)
		}
		_, err := report.LoadSyntheticReport(dir)
		if (err == nil) != c.want && !(c.scopes == nil) {
			t.Errorf("%s: LoadSyntheticReport err = %v", name, err)
		}
	}
}
