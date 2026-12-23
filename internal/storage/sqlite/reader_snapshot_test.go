package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

// With the primary connection busy (Store.mu held, as during a write), the hot
// search reads still finish from the WAL reader pool, see committed data, and
// later reads see a revision and a deletion.
func TestSearchReadsDoNotWaitForPrimaryWriter(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e1": {"alpha beta"}, "e2": {"gamma delta"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	docs := []model.IndexDocument{f.doc("a", "e1", p.ID, "alpha beta", 1, "alpha beta"), f.doc("a", "e2", p.ID, "gamma delta", 1, "gamma delta")}
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(2, 0)); err != nil {
		t.Fatal(err)
	}
	span := func(key string, rev int64, n int) model.SpanRef {
		return model.SpanRef{EventID: "a/" + key, Revision: rev, PartIndex: 0, Start: 0, End: n}
	}
	scope := model.SourceScope{ConversationID: "conv-a"}

	// reads runs the hot-path reads while the primary is busy; the deadline only guards against a hang.
	reads := func(check func(t *testing.T)) {
		t.Helper()
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer cancel()
		prev := f.ctx
		f.ctx = ctx
		defer func() { f.ctx = prev }()
		done := make(chan struct{})
		go func() { defer close(done); check(t) }()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("search read waited for the busy primary")
		}
	}

	reads(func(t *testing.T) {
		ok, err := f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{span("e1", 1, 10), span("e2", 1, 11)})
		if err != nil || len(ok) != 2 || !ok[0] || !ok[1] {
			t.Errorf("filter %v %v", ok, err)
		}
		page, err := f.s.QueryLexical(f.ctx, owner, "a", g.ID, "gamma", 5)
		if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != docs[1].ID {
			t.Errorf("fts %+v %v", page, err)
		}
		page, err = f.s.QueryScopedLexical(f.ctx, owner, "a", g.ID, "alpha", 5, scope)
		if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != docs[0].ID {
			t.Errorf("scoped fts %+v %v", page, err)
		}
		if m, err := f.s.ActiveGeneration(f.ctx, owner, "a", model.GenerationLexical); err != nil || m.ID != g.ID {
			t.Errorf("active %+v %v", m, err)
		}
		if _, err := f.s.OpenGeneration(f.ctx, owner, "a", g.ID); err != nil {
			t.Errorf("open generation %v", err)
		}
		if c, k, err := f.s.Watermarks(f.ctx, owner, "a"); err != nil || c != 1 || k != 0 {
			t.Errorf("watermarks %d %d %v", c, k, err)
		}
		if e, err := f.s.OpenEvent(f.ctx, owner, model.SourceRef{EventID: "a/e1"}); err != nil || e.Revision != 1 {
			t.Errorf("event %+v %v", e, err)
		}
		if q, err := f.s.OpenSpan(f.ctx, owner, span("e1", 1, 5)); err != nil || q.Text != "alpha" {
			t.Errorf("span %+v %v", q, err)
		}
		if c, err := f.s.OpenConversation(f.ctx, owner, "conv-a"); err != nil || c.ID != "conv-a" {
			t.Errorf("conversation %+v %v", c, err)
		}
	})

	// A committed revision is seen by the next reads: the old span is no longer current.
	f.imp("a", "art", map[string][]string{"e1": {"alpha beta changed"}})
	ok, err := f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{span("e1", 1, 10), span("e2", 1, 11)})
	if err != nil || ok[0] || !ok[1] {
		t.Fatalf("after revision %v %v", ok, err)
	}
	if e, err := f.s.OpenEvent(f.ctx, owner, model.SourceRef{EventID: "a/e1"}); err != nil || e.Revision != 2 {
		t.Fatalf("revised event %+v %v", e, err)
	}

	// After deletion the same reads refuse the data.
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art"); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.OpenEvent(f.ctx, owner, model.SourceRef{EventID: "a/e2"})
	is(t, err, model.ErrDeleted, "deleted event")
	ok, err = f.s.FilterCurrent(f.ctx, owner, "a", []model.SpanRef{span("e2", 1, 11)})
	if err != nil || ok[0] {
		t.Fatalf("after delete %v %v", ok, err)
	}
	if c, k, err := f.s.Watermarks(f.ctx, owner, "a"); err != nil || k == 0 || c == 0 {
		t.Fatalf("watermarks after delete %d %d %v", c, k, err)
	}
}
