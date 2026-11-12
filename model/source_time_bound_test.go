package model

import (
	"testing"
	"time"
)

func TestNotAfterShapeAndEventInvariant(t *testing.T) {
	at := time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC) // real time of writing
	bound := func(src string) *SourceTime {
		return &SourceTime{At: "2026-11-12T10:00:00Z", Precision: SourceTimeNotAfter, Source: src}
	}
	cases := []struct {
		name string
		occ  *time.Time
		st   *SourceTime
		ok   bool
	}{
		{"file_mtime", nil, bound("file_mtime"), true},
		{"git_commit", nil, bound("git_commit"), true},
		{"with occurred_at", &at, bound("file_mtime"), false},
		{"source write_event is not a bound", nil, bound("write_event"), false},
		{"source source_record is not a bound", nil, bound("source_record"), false},
		{"bad instant", nil, &SourceTime{At: "2026-11-12", Precision: SourceTimeNotAfter, Source: "file_mtime"}, false},
	}
	for _, c := range cases {
		if err := CheckEventTime(c.occ, c.st); (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		}
	}
}

func TestWireEventTimeNotAfter(t *testing.T) {
	st := &SourceTime{At: "2026-11-12T10:00:00Z", Precision: SourceTimeNotAfter, Source: "git_commit"}
	if g := WireEventTime(nil, st); g == nil || *g != "≤2026-11-12T10:00:00Z" {
		t.Fatalf("bound wire %v", g)
	}
}
