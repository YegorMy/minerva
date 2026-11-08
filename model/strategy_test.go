package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEffectiveStrategy(t *testing.T) {
	for in, want := range map[SearchStrategy]SearchStrategy{
		"":                                StrategyAutoV1,
		StrategyAutoV1:                    StrategyAutoV1,
		StrategyHybridRRFV1:               StrategyHybridRRFV1,
		StrategyDenseOnlyV1:               StrategyDenseOnlyV1,
		StrategyDenseIdentifierPriorityV1: StrategyDenseIdentifierPriorityV1,
	} {
		got, err := EffectiveStrategy(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	for _, in := range []SearchStrategy{"AUTO-V1", "auto", "dense", "dense-identifier-priority", "HYBRID-RRF-V1"} {
		if _, err := EffectiveStrategy(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: want ErrInvalid, got %v", in, err)
		}
	}
}

func TestSearchEvidenceRequestStrategyJSON(t *testing.T) {
	b, err := json.Marshal(SearchEvidenceRequest{SpaceID: "s", Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "strategy") {
		t.Fatalf("empty strategy must be omitted: %s", b)
	}
	b, _ = json.Marshal(SearchEvidenceRequest{Strategy: StrategyDenseOnlyV1})
	var back SearchEvidenceRequest
	if err := json.Unmarshal(b, &back); err != nil || back.Strategy != StrategyDenseOnlyV1 {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}

func TestSearchStrategyConcrete(t *testing.T) {
	for s, want := range map[SearchStrategy]bool{
		StrategyHybridRRFV1: true, StrategyDenseOnlyV1: true, StrategyDenseIdentifierPriorityV1: true,
		StrategyAutoV1: false, "": false, "auto": false, "bogus": false,
	} {
		if s.Concrete() != want {
			t.Errorf("%q: Concrete() want %v", s, want)
		}
	}
}
