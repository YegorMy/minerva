package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func TestSourceBounds(t *testing.T) {
	for _, tc := range []struct{ from, until, zone, start, end string }{
		{"2026-03-08", "2026-03-08", "America/New_York", "2026-03-08T05:00:00Z", "2026-03-09T04:00:00Z"},
		{"2026-11-01", "2026-11-01", "America/New_York", "2026-11-01T04:00:00Z", "2026-11-02T05:00:00Z"},
		{"2018-11-04", "2018-11-04", "America/Sao_Paulo", "2018-11-04T03:00:00Z", "2018-11-05T02:00:00Z"},
		{"2026-09-01", "2026-09-01T07:22:33.123456789+07:00", "Asia/Tokyo", "2026-08-31T15:00:00Z", "2026-09-01T00:22:33.123456789Z"},
	} {
		f, u, loc, err := sourceBounds(&tc.from, &tc.until, tc.zone)
		if err != nil || loc == nil || f.UTC().Format(time.RFC3339Nano) != tc.start || u.UTC().Format(time.RFC3339Nano) != tc.end {
			t.Errorf("%+v: %v %v %v", tc, f, u, err)
		}
	}
}

func TestSourceCLIUsesConfiguredCalendar(t *testing.T) {
	e := newEvEnv(t)
	bounds := map[string]any{"space_id": "personal", "text": "зимородок", "from": "1969-12-31", "until": "1969-12-31"}
	raw, _, err := e.run("source", "search", "--time-zone", "America/New_York", "--request", toolRequest(t, e.dir, bounds))
	var search struct{ Result model.SearchPage }
	if err != nil || json.Unmarshal([]byte(raw), &search) != nil || len(search.Result.Results) != 1 {
		t.Fatal(raw, err)
	}
	delete(bounds, "text")
	bounds["scope"] = model.SourceScope{ConversationID: search.Result.Results[0].ConversationID}
	raw, _, err = e.run("source", "timeline", "--time-zone", "America/New_York", "--request", toolRequest(t, e.dir, bounds))
	var timeline struct{ Result model.SourcePage }
	if err != nil || json.Unmarshal([]byte(raw), &timeline) != nil || len(timeline.Result.Items) != 2 {
		t.Fatal(raw, err)
	}
}
