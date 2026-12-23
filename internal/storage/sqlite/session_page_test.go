package sqlite

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestSessionBackPageSeeksBeforeLoadingBodies(t *testing.T) {
	f := navFixture(t)
	// A damaged body before the requested pages makes an accidental full read observable.
	if _, err := f.s.db.Exec("UPDATE event_revisions SET body='unreadable' WHERE event_id='root'"); err != nil {
		t.Fatal(err)
	}
	r := model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}, Order: "session_back", Limit: 2}
	p, err := f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || p.PathStatus != "session_arrival" || !reflect.DeepEqual(messageIDs(p), []string{"unknown", "day"}) || p.NextBefore == nil {
		t.Fatalf("first page %+v %v", p, err)
	}
	r.Before = p.NextBefore
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"leaf", "sibling"}) || p.NextBefore == nil {
		t.Fatalf("second page %+v %v", p, err)
	}
	r.Before = p.NextBefore
	r.MaxBytes = 4
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"chosen"}) || p.TruncationReason != "bytes" || p.NextBefore == nil {
		t.Fatalf("byte page %+v %v", p, err)
	}
	r.Before = &model.SourceRef{EventID: "other", Revision: 1}
	if _, err = f.s.SourceTimeline(f.ctx, owner, r); !errors.Is(err, model.ErrDenied) {
		t.Fatal("cross-session cursor", err)
	}
	r.Before = &model.SourceRef{EventID: "day", Revision: 2}
	if _, err = f.s.SourceTimeline(f.ctx, owner, r); !errors.Is(err, model.ErrConflict) {
		t.Fatal("stale cursor", err)
	}
	rows, err := f.s.db.Query("EXPLAIN QUERY PLAN "+sessionPageSQL+sessionSeekSQL+sessionOrderSQL, "c1", 5, "day", 3)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var a, b, c int
		var detail string
		if err := rows.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "SEARCH o USING COVERING INDEX session_event_page") || strings.Contains(plan.String(), "TEMP B-TREE") || strings.Contains(plan.String(), "SCAN ") {
		t.Fatalf("unbounded page plan: %s", plan.String())
	}
}

func TestSearchTierFollowsExactRevision(t *testing.T) {
	f := newFx(t)
	f.imp("a", "one", map[string][]string{"e1": {"needle before"}, "e2": {"needle beside"}})
	f.imp("a", "tool-run", map[string][]string{"tool": {"needle tool"}})
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body=json_set(body,'$.parts[0].kind','tool_result') WHERE event_id='a/tool'`); err != nil {
		t.Fatal(err)
	}
	q := model.SearchQuery{SpaceID: "a", Text: "needle", Limit: 5}
	count := func(tier string, want int) {
		t.Helper()
		q.Tier = tier
		p, err := f.s.Search(f.ctx, owner, q)
		if err != nil || len(p.Results) != want || p.Tier != tier {
			t.Fatalf("%s: %+v %v", tier, p, err)
		}
		for _, h := range p.Results {
			if h.Ref.EventID == "a/tool" && h.Tier != "" {
				t.Fatal("tool record has a tier", h)
			}
			if tier != "" && tier != "all" && h.Tier != tier {
				t.Fatal("tier missing from hit", h)
			}
		}
	}
	count("short", 2)
	count("long", 0)
	if _, err := f.s.db.Exec("INSERT INTO sleep_receipts(event_id,revision) VALUES('a/e1',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO sleep_receipts VALUES('a/tool',1)"); err != nil {
		t.Fatal(err)
	}
	count("long", 1)
	count("short", 1)
	count("all", 3)
	count("", 3)
	f.imp("a", "two", map[string][]string{"e1": {"needle revised"}})
	count("short", 2)
	count("long", 0)
	q.Tier = "context"
	if _, err := f.s.Search(f.ctx, owner, q); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("accepted unsupported tier", err)
	}
}

func TestSessionOrderBackfillsOlderStore(t *testing.T) {
	f := navFixture(t)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	db := openRaw(t, f.root)
	_, err := db.Exec(withoutEvidenceReuse(t) + "DROP TRIGGER session_event_occurrence; DROP TRIGGER session_event_deleted; DROP TABLE session_event_order; DROP TABLE sleep_receipts; PRAGMA user_version=14")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	p, err := f.s.SourceTimeline(f.ctx, owner, model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}, Order: "session_back", Before: &model.SourceRef{EventID: "chosen", Revision: 1}})
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"root"}) || p.Truncated {
		t.Fatalf("upgraded page %+v %v", p, err)
	}
}

func TestArrivalUpgradeKeepsHistoricalPositions(t *testing.T) {
	f := newFx(t)
	f.imp("a", "old", map[string][]string{"e1": {"first"}, "e2": {"second"}})
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	db := openRaw(t, f.root)
	_, err := db.Exec(withoutEvidenceReuse(t) + `DROP TRIGGER session_event_occurrence;
UPDATE session_event_order SET ordinal=CASE event_id WHEN 'a/e1' THEN 300 ELSE 31 END;
PRAGMA user_version=15`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.imp("a", "new", map[string][]string{"e1": {"first edited"}, "e3": {"arrival"}})
	for event, want := range map[string]int{"a/e1": 300, "a/e2": 31, "a/e3": 301} {
		var pos int
		if err := f.s.db.QueryRow("SELECT ordinal FROM session_event_order WHERE event_id=?", event).Scan(&pos); err != nil || pos != want {
			t.Fatalf("%s position %d, want %d (%v)", event, pos, want, err)
		}
	}
}
