package model

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRecallRequestValidate(t *testing.T) {
	q := []string{"tea"}
	mut := func(f func(*RecallRequest)) RecallRequest {
		r := RecallRequest{SpaceID: "s", Queries: []string{"tea"}}
		f(&r)
		return r
	}
	queries := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "q"
		}
		return out
	}
	tests := []struct {
		name string
		r    RecallRequest
		ok   bool
	}{
		{"empty mode, no position", RecallRequest{SpaceID: "s", Queries: q}, true},
		{"current", RecallRequest{SpaceID: "s", Queries: q, Mode: "current"}, true},
		{"historical", RecallRequest{SpaceID: "s", Queries: q, Mode: "historical"}, false},
		{"unknown mode", RecallRequest{SpaceID: "s", Queries: q, Mode: "future"}, false},
		{"position", RecallRequest{SpaceID: "s", Queries: q, Position: "ctx1"}, false},
		{"position and current", RecallRequest{SpaceID: "s", Queries: q, Position: "ctx1", Mode: "current"}, false},
		// kinds
		{"kind belief", mut(func(r *RecallRequest) { r.Kinds = []string{"belief"} }), true},
		{"kind summary", mut(func(r *RecallRequest) { r.Kinds = []string{"summary"} }), false},
		{"kind source_card", mut(func(r *RecallRequest) { r.Kinds = []string{"belief", "source_card"} }), false},
		// continuation
		{"continuation", mut(func(r *RecallRequest) { r.Continuation = "c" }), false},
		// queries
		{"no queries", RecallRequest{}, false},
		{"8 queries", RecallRequest{SpaceID: "s", Queries: queries(8)}, true},
		{"9 queries", RecallRequest{SpaceID: "s", Queries: queries(9)}, false},
		{"empty query", RecallRequest{SpaceID: "s", Queries: []string{""}}, false},
		{"query 2 KiB", RecallRequest{SpaceID: "s", Queries: []string{strings.Repeat("a", 2048)}}, true},
		{"query over 2 KiB", RecallRequest{SpaceID: "s", Queries: []string{strings.Repeat("a", 2049)}}, false},
		{"query invalid utf8", RecallRequest{SpaceID: "s", Queries: []string{"\xff"}}, false},
		{"query russian", RecallRequest{SpaceID: "s", Queries: []string{"какой чай я люблю"}}, true},
		// budgets
		{"max items 100", mut(func(r *RecallRequest) { r.MaxItems = 100 }), true},
		{"max items 101", mut(func(r *RecallRequest) { r.MaxItems = 101 }), false},
		{"max items negative", mut(func(r *RecallRequest) { r.MaxItems = -1 }), false},
		{"max tokens 65536", mut(func(r *RecallRequest) { r.MaxTokens = 65536 }), true},
		{"max tokens 65537", mut(func(r *RecallRequest) { r.MaxTokens = 65537 }), false},
		{"max tokens negative", mut(func(r *RecallRequest) { r.MaxTokens = -5 }), false},
		// statuses
		{"statuses known", mut(func(r *RecallRequest) { r.Statuses = []string{StatusActive, StatusCandidate} }), true},
		{"status unknown", mut(func(r *RecallRequest) { r.Statuses = []string{"maybe"} }), false},
		{"status duplicate", mut(func(r *RecallRequest) { r.Statuses = []string{StatusActive, StatusActive} }), false},
		// strategy
		{"strategy known", mut(func(r *RecallRequest) { r.Strategy = StrategyHybridRRFV1 }), true},
		{"strategy unknown", mut(func(r *RecallRequest) { r.Strategy = "magic" }), false},
	}
	for _, tc := range tests {
		err := tc.r.Validate()
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestRecallRequestNormalize(t *testing.T) {
	n := RecallRequest{SpaceID: "s", Queries: []string{"x"}}.Normalize()
	if n.MaxItems != 20 || n.MaxTokens != 8192 || !reflect.DeepEqual(n.Statuses, []string{"active", "disputed", "completed"}) {
		t.Fatalf("defaults: %+v", n)
	}
	n = RecallRequest{MaxItems: 3, MaxTokens: 9, Statuses: []string{StatusRetracted}}.Normalize()
	if n.MaxItems != 3 || n.MaxTokens != 9 || !reflect.DeepEqual(n.Statuses, []string{StatusRetracted}) {
		t.Fatalf("set values must be kept: %+v", n)
	}
	if RecallBudgetUnit != "utf8-bytes@1" {
		t.Fatal("budget unit")
	}
}
