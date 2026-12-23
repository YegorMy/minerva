package sqlite

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func navTime(s string) *time.Time {
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return &v
}

func navFixture(t *testing.T) *fx {
	t.Helper()
	f := newFx(t)
	groups := []struct {
		id, provider, cwd, leaf string
		events                  []model.Event
	}{
		{"c1", "fix", "/work/minerva", "unknown", []model.Event{
			{ID: "root", Role: "user", OccurredAt: navTime("2026-11-01T23:00:00Z"), Parts: []model.Part{{Kind: "text", Text: "needle root"}}},
			{ID: "chosen", ParentID: "root", Role: "assistant", OccurredAt: navTime("2026-11-02T00:00:00.0000005Z"), Parts: []model.Part{{Kind: "text", Text: "needle ёж selected"}, {Kind: "tool_result", Text: "tail context"}}},
			{ID: "sibling", ParentID: "root", Role: "assistant", OccurredAt: navTime("2026-11-02T01:00:00Z"), Parts: []model.Part{{Kind: "text", Text: "needle sibling"}}},
			{ID: "leaf", ParentID: "chosen", Role: "user", OccurredAt: navTime("2026-11-03T00:00:00Z"), SourceTime: &model.SourceTime{At: "2026-11-03T00:00:00Z", Precision: model.SourceTimeInstant, Source: "source_record"}, Parts: []model.Part{{Kind: "text", Text: "needle leaf"}}},
			{ID: "day", ParentID: "leaf", Role: "user", SourceTime: &model.SourceTime{At: "2026-11-04", Precision: model.SourceTimeDay, Source: "source_record"}, Parts: []model.Part{{Kind: "text", Text: "needle calendar"}}},
			{ID: "unknown", ParentID: "day", Role: "assistant", SourceTime: &model.SourceTime{At: "2026-11-05T00:00:00Z", Precision: model.SourceTimeNotAfter, Source: "file_mtime"}, Parts: []model.Part{{Kind: "text", Text: "needle undated"}}},
		}},
		{"c2", "fix", "/work/minerva-extra", "other", []model.Event{{ID: "other", Role: "user", OccurredAt: navTime("2026-11-02T02:00:00.0000001+02:00"), Parts: []model.Part{{Kind: "text", Text: "needle other"}}}}},
		{"c3", "alt", "/work/minerva/sub", "nested", []model.Event{{ID: "nested", Role: "assistant", OccurredAt: navTime("2026-11-02T00:00:00.0000009Z"), Parts: []model.Part{{Kind: "text", Text: "needle nested"}}}}},
	}
	for _, g := range groups {
		art := app.Artifact{ID: g.id, SpaceID: "a", Digest: hexSHA("d-" + g.id), Blob: hexSHA("a") + "/" + hexSHA(g.id)}
		run, err := f.s.BeginImport(f.ctx, owner, "a", g.provider, "o", g.id, []app.Artifact{art})
		if err != nil {
			t.Fatal(err)
		}
		for i := range g.events {
			e := &g.events[i]
			e.ConversationID = g.id
			e.ExternalID = e.ID
			e.Kind = "message"
			e.Ordinal = int64(i)
			e.ArtifactID = g.id
			e.Locator = e.ID
			e.Raw = []byte(`{}`)
		}
		batch := app.Batch{Conversations: []model.Conversation{{ID: g.id, SpaceID: "a", Provider: g.provider, Origin: "o", ExternalID: g.id, ActiveLeafEventID: g.leaf, Workspace: &model.Workspace{CWD: g.cwd}}}, Events: g.events}
		if _, err = f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil {
			t.Fatal(err)
		}
		if err = f.s.FinishImport(f.ctx, owner, run, "a", "completed", 0); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func messageIDs(page model.SourcePage) []string {
	ids := []string{}
	for _, m := range page.Items {
		ids = append(ids, m.Ref.EventID)
	}
	return ids
}

func TestSourceSearchScopeAndWorkspace(t *testing.T) {
	f := navFixture(t)
	for _, tc := range []struct {
		scope          model.SourceScope
		provider, role string
		want           int
	}{
		{model.SourceScope{ConversationID: "c1"}, "", "", 6},
		{model.SourceScope{Source: &model.SourceRef{EventID: "chosen", Revision: 1}}, "", "assistant", 3},
		{model.SourceScope{WorkspacePrefix: "/work/minerva"}, "", "", 7},
		{model.SourceScope{WorkspacePrefix: "/work/minerva/"}, "alt", "assistant", 1},
		{model.SourceScope{WorkspacePrefix: "/work/minerva%"}, "", "", 0},
	} {
		page, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Scope: tc.scope, Provider: tc.provider, Role: tc.role, Limit: 100})
		if err != nil || len(page.Results) != tc.want || page.Truncated {
			t.Fatalf("scope %+v: count%d %v", tc.scope, len(page.Results), err)
		}
	}
	for _, scope := range []model.SourceScope{{ConversationID: "missing"}, {Source: &model.SourceRef{EventID: "chosen", Revision: 2}}} {
		if _, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Scope: scope}); err == nil {
			t.Fatal("bad anchor fell back to global")
		}
	}
}

func TestSourceSearchLiteralANDAndMatchSpan(t *testing.T) {
	f := newFx(t)
	tail := strings.Repeat("ёжик ", 400) + "TARGET42 ending"
	f.imp("a", "art", map[string][]string{"e": {strings.Repeat("prefix ", 300), tail}})
	page, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "TARGET42", Scope: model.SourceScope{ConversationID: "conv-a"}})
	if err != nil || len(page.Results) != 1 || page.Results[0].Span == nil {
		t.Fatal("match span missing", page, err)
	}
	h := page.Results[0]
	quote, err := f.s.OpenSpan(f.ctx, owner, *h.Span)
	if err != nil || h.Span.PartIndex != 1 || h.Span.Start == 0 || quote.Text != h.Excerpt || !strings.Contains(quote.Text, "TARGET42") || !utf8.ValidString(quote.Text) {
		t.Fatal("match window does not reopen", h, quote, err)
	}
	page, err = f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "TARGET42 absent", Scope: model.SourceScope{ConversationID: "conv-a"}})
	if err != nil || len(page.Results) != 0 || page.Route != "fts5_literal" {
		t.Fatal("scoped identifier search changed AND semantics", page, err)
	}
}

func TestSourceMemoryScopeUsesExactSupportsAndPremises(t *testing.T) {
	f := navFixture(t)
	b := mustRemember(t, f, bw("", 0, "nav1", model.StatusActive, ev("chosen")))
	b2 := mustRemember(t, f, bw(b.Ref.ID, 1, "nav2", model.StatusActive, ev("other")))
	derived := mustRemember(t, f, inferred("nav-derived", b.Ref))
	union := mustRemember(t, f, bw("", 0, "nav-union", model.StatusActive, ev("chosen"), ev("other")))
	for _, tc := range []struct {
		ref   model.MemoryRef
		count int
		conv  string
	}{{b.Ref, 6, "c1"}, {b2.Ref, 1, "c2"}, {derived.Ref, 6, "c1"}} {
		q := model.SearchQuery{SpaceID: "a", Text: "needle", Scope: model.SourceScope{Memory: &tc.ref}, Limit: 100}
		page, err := f.s.Search(f.ctx, owner, q)
		if err != nil || len(page.Results) != tc.count || page.ScopeConversations != 1 {
			t.Fatalf("memory scope %+v %v", page, err)
		}
		for _, h := range page.Results {
			if h.ConversationID != tc.conv {
				t.Fatal("scope used historical protection union instead of exact provenance")
			}
		}
	}
	page, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Scope: model.SourceScope{Memory: &union.Ref}, Limit: 100})
	if err != nil || len(page.Results) != 7 || page.ScopeConversations != 2 {
		t.Fatalf("union %+v %v", page, err)
	}
	timeline, err := f.s.SourceTimeline(f.ctx, owner, model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{Memory: &b.Ref, WorkspacePrefix: "/work/minerva"}, Role: "user"})
	if err != nil || !reflect.DeepEqual(messageIDs(timeline), []string{"root", "leaf", "day"}) {
		t.Fatalf("scoped timeline %+v %v", timeline, err)
	}
	if _, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "other", Text: "needle", Scope: model.SourceScope{Memory: &b.Ref}}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("cross-space scope: %v", err)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Scope: model.SourceScope{Memory: &b.Ref}}); err == nil {
		t.Fatal("deleted memory scope became global")
	}
}

func TestSourceTimelineTimePrecisionAndLimits(t *testing.T) {
	f := navFixture(t)
	scope := mustRemember(t, f, bw("", 0, "time-scope", model.StatusActive, ev("chosen"), ev("other"), ev("nested")))
	r := model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{Memory: &scope.Ref}, From: navTime("2026-11-02T00:00:00Z"), Until: navTime("2026-11-02T00:00:01Z")}
	p, err := f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"other", "chosen", "nested"}) {
		t.Fatalf("nanosecond sort %+v %v", messageIDs(p), err)
	}
	r.From = navTime("2026-11-02T00:00:00.000000501Z")
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"nested"}) {
		t.Fatalf("exact bound %+v %v", messageIDs(p), err)
	}
	r = model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}, From: navTime("2026-11-04T12:00:00+03:00"), Until: navTime("2026-11-04T13:00:00+03:00")}
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"day"}) || p.Items[0].OccurredAt != nil || p.Items[0].SourceTime.Precision != model.SourceTimeDay {
		t.Fatalf("day %+v %v", p, err)
	}
	r = model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}}
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || len(p.Items) != 5 {
		t.Fatalf("not_after admitted %+v %v", messageIDs(p), err)
	}
	r.Limit = 2
	p, err = f.s.SourceTimeline(f.ctx, owner, r)
	if err != nil || len(p.Items) != 2 || !p.Truncated || p.TruncationReason != "limit" {
		t.Fatalf("limit %+v %v", p, err)
	}
	q := model.SearchQuery{SpaceID: "a", Text: "needle", From: navTime("2026-11-04T00:00:00+03:00"), Until: navTime("2026-11-05T00:00:00+03:00"), Scope: model.SourceScope{ConversationID: "c1"}}
	search, err := f.s.Search(f.ctx, owner, q)
	if err != nil || len(search.Results) != 1 || search.Results[0].Ref.EventID != "day" {
		t.Fatalf("fts date %+v %v", search, err)
	}
}

func TestSourceAroundSelectedBranchAndBudgets(t *testing.T) {
	f := navFixture(t)
	r := model.SourceAroundRequest{Ref: model.SourceRef{EventID: "chosen", Revision: 1}, Before: 1, After: 2}
	p, err := f.s.SourceAround(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"root", "chosen", "leaf", "day"}) || p.PathStatus != "selected" || p.Truncated {
		t.Fatalf("branch %+v %v", p, err)
	}
	r.Ref.EventID = "sibling"
	r.After = 1
	p, err = f.s.SourceAround(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"root", "sibling"}) || p.PathStatus != "ancestry_only" || !p.Truncated {
		t.Fatalf("sibling %+v %v", p, err)
	}
	r.Ref.EventID = "chosen"
	r.MaxBytes = 8
	p, err = f.s.SourceAround(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"chosen"}) || p.TruncationReason != "bytes" {
		t.Fatalf("anchor budget %+v %v", p, err)
	}
	part := p.Items[0].Parts[0]
	if part.Text != "needle " || !utf8.ValidString(part.Text) || part.Ref.End != len(part.Text) {
		t.Fatalf("clipped ref %+v", part)
	}
	r.MaxBytes = 16384
	f.s.gate = policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Operation == policy.SourceRead && req.ObjectID == "root" {
			return model.ErrDenied
		}
		return nil
	})
	if p, err = f.s.SourceAround(f.ctx, owner, r); err != nil || p.BeforeBoundary != "unavailable" || !reflect.DeepEqual(messageIDs(p), []string{"chosen", "leaf"}) {
		t.Fatalf("denied neighbor leaked %+v %v", p, err)
	}
}

func TestSourceAroundHistoricalRevisionUsesObservedLinks(t *testing.T) {
	f := navFixture(t)
	old := model.SourceRef{EventID: "chosen", Revision: 1}
	edit := func(id, parent, text string) model.Event {
		e, err := f.s.OpenEvent(f.ctx, owner, model.SourceRef{EventID: id, Revision: 1})
		if err != nil {
			t.Fatal(err)
		}
		e.ParentID, e.Parts[0].Text = parent, text
		e.ArtifactID = "c1-edit"
		return e
	}
	art := app.Artifact{ID: "c1-edit", SpaceID: "a", Digest: hexSHA("c1-edit"), Blob: hexSHA("a") + "/" + hexSHA("c1-edit")}
	run, err := f.s.BeginImport(f.ctx, owner, "a", "fix", "o", "c1-edit", []app.Artifact{art})
	if err != nil {
		t.Fatal(err)
	}
	batch := app.Batch{Events: []model.Event{edit("root", "", "edited root"), edit("chosen", "sibling", "edited choice")}}
	if result, err := f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil || result.Revised != 2 {
		t.Fatal(result, err)
	}
	if err := f.s.FinishImport(f.ctx, owner, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	r := model.SourceAroundRequest{Ref: old, Before: 1, After: 1}
	p, err := f.s.SourceAround(f.ctx, owner, r)
	if err != nil || p.PathStatus != "selected" || !reflect.DeepEqual(messageIDs(p), []string{"root", "chosen", "leaf"}) ||
		p.Items[0].Ref.Revision != 1 || p.Items[0].Parts[0].Text != "needle root" || p.Items[1].Ref != old || p.Items[1].Parts[0].Text != "needle ёж selected" {
		t.Fatalf("historical branch: %+v %v", p, err)
	}
	p, err = f.s.SourceTimeline(f.ctx, owner, model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}, Order: "branch_back", Before: &old})
	if err != nil || !reflect.DeepEqual(messageIDs(p), []string{"root"}) || p.Items[0].Ref.Revision != 1 {
		t.Fatalf("historical continuation: %+v %v", p, err)
	}
	r.Ref.Revision = 2
	p, err = f.s.SourceAround(f.ctx, owner, r)
	if err != nil || p.AfterBoundary != "unproven" || !reflect.DeepEqual(messageIDs(p), []string{"sibling", "chosen"}) || p.Items[1].Parts[0].Text != "edited choice" {
		t.Fatalf("new revision inherited old descendants: %+v %v", p, err)
	}
	// This exact child was separately observed beside both versions of its parent.
	if _, err := f.s.db.Exec("INSERT INTO occurrences (event_id,revision,artifact_id,locator,ordinal) VALUES ('chosen',1,'c1-edit','chosen-also-observed',1)"); err != nil {
		t.Fatal(err)
	}
	r.Ref, r.After = old, 0
	p, err = f.s.SourceAround(f.ctx, owner, r)
	if err != nil || p.BeforeBoundary != "unproven" || !reflect.DeepEqual(messageIDs(p), []string{"chosen"}) || p.Items[0].Ref != old {
		t.Fatalf("ambiguous historical parent: %+v %v", p, err)
	}
}

func TestSourceBranchBackAfterSelectionChanges(t *testing.T) {
	f := navFixture(t)
	r := model.SourceTimelineRequest{SpaceID: "a", Scope: model.SourceScope{ConversationID: "c1"}, Order: "branch_back", Limit: 2}
	assert := func(want []string) model.SourcePage {
		t.Helper()
		p, err := f.s.SourceTimeline(f.ctx, owner, r)
		if err != nil || !reflect.DeepEqual(messageIDs(p), want) {
			t.Fatalf("%+v: %+v %v", r, p, err)
		}
		return p
	}
	first := assert([]string{"unknown", "day"})
	if first.NextBefore == nil || first.PathStatus != "branch" {
		t.Fatal(first)
	}
	if _, err := f.s.db.Exec("UPDATE conversations SET active_leaf_event_id='sibling' WHERE id='c1'"); err != nil {
		t.Fatal(err)
	}
	r.Before = first.NextBefore
	second := assert([]string{"leaf", "chosen"})
	if second.NextBefore == nil {
		t.Fatal(second)
	}
	r.Before = second.NextBefore
	assert([]string{"root"})
	r.Before, r.Limit = nil, 0
	assert([]string{"sibling", "root"})
	r.Order = "session_back"
	assert([]string{"unknown", "day", "leaf", "sibling", "chosen", "root"})
	if _, err := f.s.db.Exec("UPDATE events SET deleted=1 WHERE id='root'"); err != nil {
		t.Fatal(err)
	}
	r.Order = "branch_back"
	p := assert([]string{"sibling"})
	if p.BeforeBoundary != "unavailable" || p.NextBefore != nil || !p.Truncated {
		t.Fatal(p)
	}
}

func TestSourceAroundQuoteOpensMessageAndCenteredWindow(t *testing.T) {
	f := navFixture(t)
	span := model.SpanRef{EventID: "chosen", Revision: 1, PartIndex: 0, Start: 7, End: 11}
	p, err := f.s.SourceAround(f.ctx, owner, model.SourceAroundRequest{Span: &span, Before: 1, After: 1})
	if err != nil || len(p.Items) != 3 || len(p.Items[1].Parts) != 2 || p.Items[1].Parts[0].Text != "needle ёж selected" || p.Items[1].Parts[1].Text != "tail context" || p.Items[1].Truncated {
		t.Fatalf("full anchor %+v %v", p, err)
	}
	text := strings.Repeat("я", 20000) + "CITATION" + strings.Repeat("ж", 20000)
	f.imp("a", "big", map[string][]string{"large": {text, "second part"}})
	span = model.SpanRef{EventID: "a/large", Revision: 1, PartIndex: 0, Start: 40000, End: 40008}
	p, err = f.s.SourceAround(f.ctx, owner, model.SourceAroundRequest{Span: &span, MaxBytes: 64})
	if err != nil || len(p.Items) != 1 || !p.Items[0].Truncated || p.TruncationReason != "bytes" {
		t.Fatalf("window %+v %v", p, err)
	}
	part := p.Items[0].Parts[0]
	if part.Ref.Start == 0 || part.Ref.Start > span.Start || part.Ref.End < span.End || len(part.Text) > 64 || !utf8.ValidString(part.Text) || part.TotalBytes != len(text) || p.Items[0].TotalParts != 2 {
		t.Fatalf("window offsets %+v", part)
	}
	if part.Text != text[part.Ref.Start:part.Ref.End] {
		t.Fatal("window lost exact source offsets")
	}
	span.PartIndex = 1
	span.Start = 0
	span.End = 6
	p, err = f.s.SourceAround(f.ctx, owner, model.SourceAroundRequest{Span: &span, MaxBytes: 64})
	if err != nil || len(p.Items[0].Parts) != 2 || p.Items[0].Parts[1].Text != "second part" {
		t.Fatalf("later cited part missing %+v %v", p, err)
	}
}

// With Store.mu and the only primary connection held, SourceAround still answers from the reader pool.
func TestSourceAroundReadsDoNotWaitForPrimaryWriter(t *testing.T) {
	f := navFixture(t)
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	tx, err := f.s.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	type result struct {
		page model.SourcePage
		err  error
	}
	done := make(chan result, 1)
	go func() {
		span := model.SpanRef{EventID: "chosen", Revision: 1, PartIndex: 0, Start: 7, End: 11}
		p, err := f.s.SourceAround(ctx, owner, model.SourceAroundRequest{Span: &span, Before: 1})
		done <- result{p, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || !reflect.DeepEqual(messageIDs(got.page), []string{"root", "chosen"}) || got.page.Items[1].Parts[0].Text != "needle ёж selected" {
			t.Fatalf("anchor and parent %v %+v", messageIDs(got.page), got.err)
		}
	case <-ctx.Done():
		t.Fatal("SourceAround waited for the busy primary")
	}
}

func TestOpenSpanCarriesSourceTime(t *testing.T) {
	f := navFixture(t)
	open := func(event, text string) model.SpanQuote {
		q, err := f.s.OpenSpan(f.ctx, owner, model.SpanRef{EventID: event, Revision: 1, PartIndex: 0, Start: 0, End: len(text)})
		if err != nil {
			t.Fatal(event, err)
		}
		return q
	}
	instant := open("leaf", "needle leaf")
	if instant.OccurredAt == nil || !instant.OccurredAt.Equal(*navTime("2026-11-03T00:00:00Z")) || instant.SourceTime == nil || instant.SourceTime.Precision != model.SourceTimeInstant {
		t.Fatalf("instant event lost its time: %+v", instant)
	}
	day := open("day", "needle calendar")
	if day.OccurredAt != nil || day.SourceTime == nil || day.SourceTime.At != "2026-11-04" || day.SourceTime.Precision != model.SourceTimeDay {
		t.Fatalf("day event: %+v", day)
	}
	bound := open("unknown", "needle undated")
	if bound.OccurredAt != nil || bound.SourceTime == nil || bound.SourceTime.At != "2026-11-05T00:00:00Z" || bound.SourceTime.Precision != model.SourceTimeNotAfter {
		t.Fatalf("not_after event: %+v", bound)
	}
}

func TestOpenSpanCarriesAuthor(t *testing.T) {
	f := newFx(t)
	art := app.Artifact{ID: "side", SpaceID: "a", Digest: hexSHA("d-side"), Blob: hexSHA("a") + "/" + hexSHA("side")}
	run, err := f.s.BeginImport(f.ctx, owner, "a", "fix", "o", "side", []app.Artifact{art})
	if err != nil {
		t.Fatal(err)
	}
	critic := &model.Author{Participant: "critic", Engine: "codex", Model: "gpt-6.2-sol"}
	events := []model.Event{
		{ID: "signed", Role: "assistant", Author: critic, Parts: []model.Part{{Kind: "text", Text: "needle signed"}}},
		{ID: "plain", ParentID: "signed", Role: "assistant", Parts: []model.Part{{Kind: "text", Text: "needle plain"}}},
	}
	for i := range events {
		e := &events[i]
		e.ConversationID, e.ExternalID, e.Kind, e.Ordinal = "side", e.ID, "message", int64(i)
		e.ArtifactID, e.Locator, e.Raw = "side", e.ID, []byte(`{}`)
	}
	batch := app.Batch{Conversations: []model.Conversation{{ID: "side", SpaceID: "a", Provider: "fix", Origin: "o", ExternalID: "side", ActiveLeafEventID: "plain"}}, Events: events}
	if _, err = f.s.CommitBatch(f.ctx, owner, run, "a", batch); err != nil {
		t.Fatal(err)
	}
	if err = f.s.FinishImport(f.ctx, owner, run, "a", "completed", 0); err != nil {
		t.Fatal(err)
	}
	open := func(event, text string) model.SpanQuote {
		q, err := f.s.OpenSpan(f.ctx, owner, model.SpanRef{EventID: event, Revision: 1, PartIndex: 0, Start: 0, End: len(text)})
		if err != nil {
			t.Fatal(event, err)
		}
		return q
	}
	if q := open("signed", "needle signed"); q.Author == nil || *q.Author != *critic {
		t.Fatalf("the span lost its author: %+v", q.Author)
	}
	if q := open("plain", "needle plain"); q.Author != nil {
		t.Fatalf("a message without an author got one: %+v", q.Author)
	}
}

func TestSourceSearchChronologicalOrder(t *testing.T) {
	f := navFixture(t)
	for _, tc := range []struct {
		order string
		limit int
		want  []string
	}{
		{"oldest", 8, []string{"root", "other", "chosen", "nested", "sibling", "leaf", "day", "unknown"}},
		{"newest", 8, []string{"day", "leaf", "sibling", "nested", "chosen", "other", "root", "unknown"}},
		{"oldest", 1, []string{"root"}},
		{"newest", 1, []string{"day"}},
	} {
		page, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Order: tc.order, Limit: tc.limit})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range page.Results {
			got = append(got, h.Ref.EventID)
			if h.OccurredAt == nil && h.SourceTime == nil {
				t.Fatal("missing time metadata", h.Ref.EventID)
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s limit %d: %v", tc.order, tc.limit, got)
		}
	}
	if _, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "needle", Order: "other"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestCalendarRangeKeepsDayPrecisionAcrossDST(t *testing.T) {
	f := navFixture(t)
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	scope := model.SourceScope{ConversationID: "c1"}
	// The day-only Nov 4 source starts at 05:00Z, even though the range
	// begins at a local midnight that still observed daylight saving.
	from := navTime("2026-10-31T00:00:00-04:00")
	for _, tc := range []struct {
		until string
		want  bool
	}{{"2026-11-04T04:30:00Z", false}, {"2026-11-04T05:00:00.000000001Z", true}} {
		until := navTime(tc.until)
		res, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: "calendar", Scope: scope, From: from, Until: until, Calendar: loc, Order: "oldest"})
		if err != nil || (len(res.Results) == 1) != tc.want {
			t.Fatal(tc, res, err)
		}
		page, err := f.s.SourceTimeline(f.ctx, owner, model.SourceTimelineRequest{SpaceID: "a", Scope: scope, From: from, Until: until, Calendar: loc})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range page.Items {
			if m.Ref.EventID == "day" {
				found = true
				if m.OccurredAt != nil || m.SourceTime.Precision != model.SourceTimeDay {
					t.Fatal(m)
				}
			}
		}
		if found != tc.want {
			t.Fatal(tc, page)
		}
	}
}
