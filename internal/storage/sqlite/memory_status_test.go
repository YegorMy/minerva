package sqlite

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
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
	status, err := f.s.memoryStatus(f.ctx, pa, request, 512)
	if err != nil || status.Reason != "scan_limit" || status.Accuracy != "unknown" || status.Boundary != nil {
		t.Fatalf("bounded path: %+v %v", status, err)
	}
	// The public budget must find the marker beyond the former 512-event cutoff.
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

func TestMemoryStatusIndexedReads(t *testing.T) {
	f := newSFX(t)
	cases := []struct {
		name, query string
		args        []any
		wants       []string
	}{
		{"session", openCodeSessionMarker, []any{"s"}, []string{"MATERIALIZE recent", "SEARCH events USING INDEX events_conversation (conversation_id=?)", "SEARCH v USING INDEX", "(event_id=? AND revision=?)"}},
		{"branch", contextBranchSQL, []any{"leaf", "s", 32768, "codex"}, []string{"CO-ROUTINE branch", "RECURSIVE STEP", "SEARCH e USING INDEX sqlite_autoindex_events_1 (id=?)", "SEARCH v USING INDEX", "(event_id=? AND revision=?)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := f.s.db.Query("EXPLAIN QUERY PLAN "+tc.query, tc.args...)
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
			for _, want := range tc.wants {
				if !strings.Contains(detail, want) {
					t.Fatalf("missing %q in query plan:\n%s", want, detail)
				}
			}
			if tc.name == "branch" && (strings.Contains(detail, "SCAN e\n") || strings.Contains(detail, "SCAN v\n") || strings.Contains(detail, "TEMP B-TREE")) {
				t.Fatalf("branch should stream point lookups:\n%s", detail)
			}
		})
	}
}

func TestMemoryStatusDeletedAncestorAndExplicitLeaf(t *testing.T) {
	f := newSFX(t)
	const conv = "gap"
	previous := f.event(conv, "parent", "", "user", "user", 1, nil, "{}")
	leaf := f.event(conv, "leaf", previous.ID, "assistant", "assistant", 2, nil, "{}")
	f.importConv("a", "claude", "o", conv, "before", previous.ID, []model.Event{previous})
	f.importConv("a", "claude", "o", conv, "after", leaf.ID, []model.Event{leaf})
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "before"); err != nil {
		t.Fatal(err)
	}
	req := model.MemoryStatusRequest{SpaceID: "a", ConversationID: conv}
	got, err := f.s.MemoryStatus(f.ctx, pa, req)
	if err != nil || got.Accuracy != "unknown" || got.Reason != "ancestry_gap" || got.Leaf == nil || got.Leaf.EventID != leaf.ID || got.Boundary != nil {
		t.Fatalf("deleted ancestor: %+v %v", got, err)
	}
	req.LeafID = previous.ID
	if got, err := f.s.MemoryStatus(f.ctx, pa, req); !errors.Is(err, model.ErrDeleted) || got.Leaf != nil {
		t.Fatalf("explicit deleted leaf: %+v %v", got, err)
	}
}
