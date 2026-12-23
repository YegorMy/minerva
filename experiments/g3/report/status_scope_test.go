package report_test

import (
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"testing"
)

func TestV3StatusMustRejectAmbiguousScopes(t *testing.T) {
	for name, scopes := range map[string][]string{
		"both rounds":     {"g3-cal-judge-synth", "g3-cal-judge-synth-r2"},
		"legacy plus cal": {"g3-cal-judge-synth", "g3-cal-judge"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := dirWith(t, scopes...)
			got, err := judge.SyntheticStatus(dir)
			if err == nil {
				t.Fatalf("SyntheticStatus accepted ambiguous scopes %v and reported legacy calls=%d cap=%d", scopes, got.Calls, got.CallsCap)
			}
		})
	}
}
