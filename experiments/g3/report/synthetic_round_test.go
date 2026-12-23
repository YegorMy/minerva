package report_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/report"
)

// A standalone synthetic run is recognised by exactly one known synthetic scope (the legacy one
// or the r2 round); two synthetic scopes or a foreign scope are never a synthetic report.

func runSpecFor(scope string) rundb.RunSpec {
	return rundb.RunSpec{Scope: scope, Kind: "judge", PlanSHA: ident.HashBytes([]byte("plan")), StageCapPico: 1, CallsCap: 10,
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

// SyntheticStatus reads exactly one known synthetic scope and refuses everything else.
func TestSyntheticStatusTableOneKnownScopeOnly(t *testing.T) {
	for name, c := range map[string]struct {
		scopes []string
		ok     bool
		cap    int
	}{
		"legacy":              {[]string{"g3-cal-judge-synth"}, true, 10},
		"r2":                  {[]string{"g3-cal-judge-synth-r2"}, true, 10},
		"both rounds":         {[]string{"g3-cal-judge-synth", "g3-cal-judge-synth-r2"}, false, 0},
		"legacy plus cal":     {[]string{"g3-cal-judge-synth", "g3-cal-judge"}, false, 0},
		"r2 plus cal":         {[]string{"g3-cal-judge-synth-r2", "g3-cal-judge"}, false, 0},
		"foreign scope only":  {[]string{"g3-cal-judge"}, false, 0},
		"unknown synth scope": {[]string{"g3-cal-judge-synth-r3"}, false, 0},
		"empty run.db":        {nil, false, 0},
	} {
		got, err := judge.SyntheticStatus(dirWith(t, c.scopes...))
		if c.ok && (err != nil || got.CallsCap != c.cap) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
