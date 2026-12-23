package extraction

import (
	"testing"

	"github.com/YegorMy/minerva/model"
)

// A not_after anchor cannot start a relative or message time (time_anchor_unknown-like, reason
// time_anchor_bound), while an absolute stated date still resolves.
func TestNormalizeTimeNotAfterAnchor(t *testing.T) {
	w := model.WindowRef{Slices: []model.WindowSlice{{Alias: "a", EventID: "ev", Zone: "Europe/Moscow",
		SourceTime: &model.SourceTime{At: "2026-11-12T10:00:00Z", Precision: model.SourceTimeNotAfter, Source: "file_mtime"}}}}
	for name, it := range map[string]ItemTime{
		"message_time": {Kind: TimeMessage, Anchor: ptr("a")},
		"yesterday":    {Kind: TimeAnchorOffsetDays, Anchor: ptr("a"), OffsetDays: ptr(int64(-1))},
		"today":        {Kind: TimeAnchorOffsetDays, Anchor: ptr("a"), OffsetDays: ptr(int64(0))},
	} {
		r, err := NormalizeTime("occurred_at", it, w)
		if err != nil || r.Time != nil || r.Norm.Method != TimeUnknown || len(r.Notes) != 1 || r.Notes[0] != model.ReasonTimeAnchorBound {
			t.Fatalf("%s: %+v %v", name, r, err)
		}
	}
	r, err := NormalizeTime("occurred_at", ItemTime{Kind: TimeStatedDate, Date: ptr("2026-10-01")}, w)
	if err != nil || r.Time == nil || r.Precision != model.PrecisionDay || r.Time.Format("2006-01-02") != "2026-10-01" {
		t.Fatalf("absolute date: %+v %v", r, err)
	}
}
