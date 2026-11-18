package sqlite

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"aluna/minerva/model"
)

func TestMemoryStatusBoundedBranch(t *testing.T) {
	f := newSFX(t)
	const conv = "long"
	var events []model.Event
	parent := ""
	for i := 0; i < 513; i++ {
		id := fmt.Sprintf("tip-%d", i)
		kind, raw := "assistant", "{}"
		if i == 0 {
			kind, raw = "system", `{"type":"system","subtype":"compact_boundary"}`
		}
		events = append(events, f.event(conv, id, parent, "", kind, int64(i+1), nil, raw))
		parent = id
	}
	f.importConv("a", "claude", "o", conv, "input", parent, events)
	request := model.MemoryStatusRequest{SpaceID: "a", ConversationID: conv}
	status, err := f.s.MemoryStatus(f.ctx, pa, request)
	if err != nil || status.Reason != "scan_limit" || status.Accuracy != "unknown" || status.Boundary != nil {
		t.Fatalf("bounded path: %+v %v", status, err)
	}
	request.LeafID = "tip-511"
	status, err = f.s.MemoryStatus(f.ctx, pa, request)
	if err != nil || status.Boundary == nil || status.Boundary.EventID != "tip-0" {
		t.Fatalf("boundary at scan limit: %+v %v", status, err)
	}
	f.deny("tip-0")
	if got, err := f.s.MemoryStatus(f.ctx, pa, request); !errors.Is(err, model.ErrDenied) || got.Leaf != nil {
		t.Fatalf("denied boundary leaked: %+v %v", got, err)
	}
	request.SpaceID = "b"
	if _, err := f.s.MemoryStatus(f.ctx, owner, request); !errors.Is(err, model.ErrDenied) {
		t.Fatal("wrong space", err)
	}
}

func TestMemoryStatusSummaryWithoutItsBoundary(t *testing.T) {
	f := newSFX(t)
	const conv = "session"
	f.importConv("a", "claude", "o", conv, "input", "s", []model.Event{
		f.event(conv, "old", "", "", "system", 1, nil, `{"type":"system","subtype":"compact_boundary"}`),
		f.event(conv, "intervening", "old", "assistant", "assistant", 2, nil, "{}"),
		f.event(conv, "s", "intervening", "user", "user", 3, nil, `{"type":"user","isCompactSummary":true}`),
	})
	status, err := f.s.MemoryStatus(f.ctx, pa, model.MemoryStatusRequest{SpaceID: "a", ConversationID: conv})
	if err != nil || status.Accuracy != "partial" || status.Reason != "compact_summary" || status.Summary == nil || status.Boundary != nil {
		t.Fatalf("unrelated markers paired: %+v %v", status, err)
	}
}

func TestOpenCodeSessionMarkerLimitsIDsBeforeParts(t *testing.T) {
	f := newSFX(t)
	rows, err := f.s.db.Query("EXPLAIN QUERY PLAN "+openCodeSessionMarker, "s")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	detail := strings.Join(plan, "\n")
	for _, want := range []string{"MATERIALIZE recent", "SEARCH events USING INDEX events_conversation (conversation_id=?)", "SEARCH v USING INDEX", "(event_id=? AND revision=?)"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("session page must bound IDs before opening revisions:\n%s", detail)
		}
	}
}
