package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBeliefWriteTimePrecisionValidation(t *testing.T) {
	d := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	base := func() BeliefWrite {
		return BeliefWrite{SpaceID: "a", Statement: "s", RecordKind: RecordFact, Basis: BasisUnsupported, Status: StatusActive}
	}
	cases := []struct {
		name string
		mut  func(*BeliefWrite)
		ok   bool
	}{
		{"no precision", func(*BeliefWrite) {}, true},
		{"time without precision (legacy)", func(w *BeliefWrite) { w.ValidFrom = &d }, true},
		{"valid_from day", func(w *BeliefWrite) { w.ValidFrom, w.ValidFromPrecision = &d, PrecisionDay }, true},
		{"occurred_at instant", func(w *BeliefWrite) { w.OccurredAt, w.OccurredAtPrecision = &d, PrecisionInstant }, true},
		{"valid_until day", func(w *BeliefWrite) { w.ValidUntil, w.ValidUntilPrecision = &d, PrecisionDay }, true},
		{"precision without time", func(w *BeliefWrite) { w.ValidFromPrecision = PrecisionDay }, false},
		{"occurred_at precision without time", func(w *BeliefWrite) { w.OccurredAtPrecision = PrecisionInstant }, false},
		{"valid_until precision without time", func(w *BeliefWrite) { w.ValidUntilPrecision = PrecisionInstant }, false},
		{"month is not produced", func(w *BeliefWrite) { w.ValidFrom, w.ValidFromPrecision = &d, "month" }, false},
		{"unknown is provenance only", func(w *BeliefWrite) { w.ValidFrom, w.ValidFromPrecision = &d, "unknown" }, false},
	}
	for _, c := range cases {
		w := base()
		c.mut(&w)
		err := w.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: not ErrInvalid", c.name)
		}
	}
}

func TestPrecisionFieldsOmittedWhenEmpty(t *testing.T) {
	d := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	w := BeliefWrite{SpaceID: "a", Statement: "s", RecordKind: RecordFact, Basis: BasisUnsupported, Status: StatusActive, ValidFrom: &d}
	b, _ := json.Marshal(w)
	if strings.Contains(string(b), "precision") {
		t.Fatalf("empty precision serialised: %s", b)
	}
	b, _ = json.Marshal(Belief{ID: "x", ValidFrom: &d})
	if strings.Contains(string(b), "precision") {
		t.Fatalf("empty precision serialised in Belief: %s", b)
	}
	b, _ = json.Marshal(RecallItem{ValidFrom: &d})
	if strings.Contains(string(b), "precision") {
		t.Fatalf("empty precision serialised in RecallItem: %s", b)
	}
	w.ValidFromPrecision = PrecisionDay
	b, _ = json.Marshal(w)
	if !strings.Contains(string(b), `"valid_from_precision":"day"`) {
		t.Fatalf("precision not serialised: %s", b)
	}
}
