package model

import (
	"testing"
	"time"
)

func TestSourceTimeShapeAndEventInvariant(t *testing.T) {
	at := time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC)
	day := &SourceTime{At: "2026-11-12", Precision: SourceTimeDay, Source: "frontmatter_created"}
	cases := []struct {
		name string
		occ  *time.Time
		st   *SourceTime
		ok   bool
	}{
		{"nil", nil, nil, true},
		{"nil with instant occurred_at", &at, nil, true},
		{"day", nil, day, true},
		{"day with occurred_at", &at, day, false},
		{"instant", &at, InstantSourceTime(at, "source_record"), true},
		{"instant without occurred_at", nil, InstantSourceTime(at, "source_record"), false},
		{"instant differs", &at, InstantSourceTime(at.Add(time.Second), "source_record"), false},
		{"day with time of day", nil, &SourceTime{At: "2026-11-12T00:00:00Z", Precision: SourceTimeDay, Source: "x"}, false},
		{"impossible day", nil, &SourceTime{At: "2026-02-30", Precision: SourceTimeDay, Source: "x"}, false},
		{"no source", nil, &SourceTime{At: "2026-11-12", Precision: SourceTimeDay}, false},
		{"unknown precision", nil, &SourceTime{At: "2026-11-12", Precision: "month", Source: "x"}, false},
	}
	for _, c := range cases {
		if err := CheckEventTime(c.occ, c.st); (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		}
	}
}

func TestWireEventTimeDayIsADate(t *testing.T) {
	day := &SourceTime{At: "2026-11-12", Precision: SourceTimeDay, Source: "frontmatter_created"}
	if g := WireEventTime(nil, day); g == nil || *g != "2026-11-12" {
		t.Fatalf("day wire %v", g)
	}
	at := time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC)
	if g := WireEventTime(&at, InstantSourceTime(at, "source_record")); g == nil || *g != "2026-11-12T20:55:00Z" {
		t.Fatalf("instant wire %v", g)
	}
	if WireEventTime(nil, nil) != nil {
		t.Fatal("nil stays nil")
	}
}

func TestTimePolicyBumpChangesConfigIdentity(t *testing.T) {
	cur := testConfig()
	old := cur
	old.TimePolicy = "time-policy/1"
	if cur.TimePolicy != "time-policy/2" || cur.ID() == old.ID() || cur.MapperID() == old.MapperID() {
		t.Fatal("day-time semantics must have a separate config and mapper identity")
	}
}

func TestResolverBumpChangesConfigIdentity(t *testing.T) {
	cur := testConfig()
	old := cur
	old.ResolverVersion = ResolverExactVersion
	if cur.ResolverVersion != "quote-resolver/2" || cur.ID() == old.ID() || cur.MapperID() == old.MapperID() {
		t.Fatal("normalizing resolver must have a separate config and mapper identity")
	}
}
