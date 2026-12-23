package extraction

import (
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func dayWin(day, zone string) model.WindowRef {
	return model.WindowRef{Slices: []model.WindowSlice{{Alias: "a", EventID: "ev", EventRevision: 1, Role: "user", Zone: zone,
		SourceTime: &model.SourceTime{At: day, Precision: model.SourceTimeDay, Source: "frontmatter_created"}}}}
}

// A day anchor is a calendar date: relative dates resolve in calendar days, precision day, with no
// zone shift ("вчера" = -1, "в пятницу" = +N), whatever zone the binding has or lacks.
func TestNormalizeTimeDayAnchor(t *testing.T) {
	anchor := ptr("a")
	cases := []struct {
		name, day, zone string
		it              ItemTime
		want            string
		method          string
	}{
		{"message_time is the day", "2026-11-12", "Europe/Moscow", ItemTime{Kind: TimeMessage, Anchor: anchor}, "2026-11-12", TimeMessage},
		{"вчера across a month edge", "2026-11-01", "Pacific/Kiritimati", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: anchor, OffsetDays: ptr(int64(-1))}, "2026-10-31", TimeAnchorOffsetDays},
		{"в пятницу (+1 from Thursday)", "2026-11-12", "America/Los_Angeles", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: anchor, OffsetDays: ptr(int64(1))}, "2026-11-13", TimeAnchorOffsetDays},
		{"no zone needed", "2026-11-12", "", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: anchor, OffsetDays: ptr(int64(0))}, "2026-11-12", TimeAnchorOffsetDays},
	}
	for _, c := range cases {
		r, err := NormalizeTime("occurred_at", c.it, dayWin(c.day, c.zone))
		if err != nil || r.Time == nil || r.Precision != model.PrecisionDay || r.Norm.Method != c.method || r.Norm.Precision != "day" || len(r.Notes) != 0 {
			t.Fatalf("%s: %+v %v", c.name, r, err)
		}
		if got := r.Time.Format(time.RFC3339); got != c.want+"T00:00:00Z" {
			t.Fatalf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

// An instant anchor and a missing time behave as before: unknown stays unknown with its reason.
func TestNormalizeTimeInstantAndNilUnchangedWithSourceTime(t *testing.T) {
	at := time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC)
	w := model.WindowRef{Slices: []model.WindowSlice{{Alias: "a", EventID: "ev", OccurredAt: &at, Zone: "Europe/Moscow",
		SourceTime: model.InstantSourceTime(at, "source_record")}}}
	r, err := NormalizeTime("occurred_at", ItemTime{Kind: TimeMessage, Anchor: ptr("a")}, w)
	if err != nil || r.Precision != model.PrecisionInstant || !r.Time.Equal(at) {
		t.Fatalf("instant: %+v %v", r, err)
	}
	r, err = NormalizeTime("occurred_at", ItemTime{Kind: TimeAnchorOffsetDays, Anchor: ptr("a"), OffsetDays: ptr(int64(1))}, w)
	if err != nil || r.Time.Format("2006-01-02") != "2026-11-13" {
		t.Fatalf("instant offset in Moscow: %+v %v", r, err)
	}
	r, err = NormalizeTime("occurred_at", ItemTime{Kind: TimeMessage, Anchor: ptr("a")}, winWith(nil, ""))
	if err != nil || r.Time != nil || len(r.Notes) != 1 || r.Notes[0] != model.ReasonTimeAnchorUnknown {
		t.Fatalf("nil: %+v %v", r, err)
	}
}
