package sqlite

import (
	"context"
	"errors"
	"github.com/YegorMy/minerva/policy"
	"testing"

	"github.com/YegorMy/minerva/internal/heap"
	"github.com/YegorMy/minerva/model"
)

func heapLevels(n int) [4]heap.Level {
	leaf := heap.Level{Count: n, Membership: make([]int, n)}
	for i := range n {
		leaf.Membership[i] = i
	}
	return [4]heap.Level{leaf, {Count: 1, Membership: make([]int, n)}, {Count: 1, Membership: []int{0}}, {Count: 1, Membership: []int{0}}}
}

func (f *fx) heapVector(space string) string {
	f.t.Helper()
	m := f.begin(space, model.GenerationVector, f.proj().ID, f.emb(true).ID)
	var active string
	f.s.db.QueryRow("SELECT generation_id FROM active_generations WHERE space_id=? AND kind='vector'", space).Scan(&active)
	if err := f.s.PublishGeneration(f.ctx, owner, space, m.ID, active, seal(0, 0)); err != nil {
		f.t.Fatal(err)
	}
	return m.ID
}

func (f *fx) heapDraft(space, gen string) string {
	f.t.Helper()
	id, err := f.s.BeginHeap(f.ctx, owner, space, gen, "C8-test")
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func TestHeapDraftFrozenAndPrivate(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"one": {"first"}})
	f.imp("b", "art2", map[string][]string{"two": {"second"}})
	gen := f.heapVector("a")
	id := f.heapDraft("a", gen)
	f.imp("a", "art3", map[string][]string{"later": {"late"}})
	if n := count(t, f.s, "SELECT count(*) FROM heap_members WHERE generation=? AND event_id='a/one' AND revision=1", id); n != 1 {
		t.Fatal(n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_members WHERE generation=?", id); n != 1 {
		t.Fatal(n)
	}
	if r, err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(1), []model.SourceRef{{EventID: "a/later", Revision: 1}}, nil); err != nil || r.Skipped != 1 {
		t.Fatal(r, err)
	}
	f.reopen()
	if n := count(t, f.s, "SELECT count(*) FROM heap_active"); n != 0 {
		t.Fatal(n)
	}
	id = f.heapDraft("a", gen)
	if _, err := f.s.StageHeap(f.ctx, owner, "b", id, heapLevels(1), []model.SourceRef{{EventID: "a/one", Revision: 1}}, nil); err != model.ErrConflict {
		t.Fatal(err)
	}
	if _, err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(1), []model.SourceRef{{EventID: "a/one", Revision: 1}}, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_nodes WHERE generation=? AND (parent=0 OR level=4 AND parent IS NULL)", id); n != 4 {
		t.Fatal(n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_members WHERE generation=? AND how='vector' AND leaf=0", id); n != 1 {
		t.Fatal(n)
	}
}

func refs(keys ...string) []model.SourceRef {
	var out []model.SourceRef
	for _, key := range keys {
		out = append(out, model.SourceRef{EventID: "a/" + key, Revision: 1})
	}
	return out
}

func TestHeapPublishThroughImportsAndVectorRecycling(t *testing.T) {
	f := newFx(t)
	for _, k := range []string{"orphan", "p", "q", "child", "previous", "gone", "stale", "lag", "hidden"} {
		f.imp("a", k, map[string][]string{k: {"needle " + k}})
	}
	if _, err := f.s.db.Exec("UPDATE event_revisions SET body=json_set(body,'$.parent_id','a/p') WHERE event_id='a/child'"); err != nil {
		t.Fatal(err)
	}
	p, e := f.proj().ID, f.emb(true).ID
	seal := model.Seal{ScanComplete: true, Documents: 1, Vectors: 1, RetainSpare: true, EmbeddingInputPolicy: "test/1"}
	full := func(previous string) string {
		t.Helper()
		m := f.begin("a", model.GenerationVector, p, e)
		d := f.doc("a", "p", p, "needle p", 1, "needle p")
		if err := f.s.PutDocuments(f.ctx, owner, "a", m.ID, []model.IndexDocument{d}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PutVectors(f.ctx, owner, "a", m.ID, []string{d.ID}, [][]float32{{1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, previous, seal); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	first := full("")
	f.imp("a", "update-lag", map[string][]string{"lag": {"needle updated lag"}})
	id := f.heapDraft("a", first)
	abandoned := f.heapDraft("a", first)
	f.imp("a", "new", map[string][]string{"new": {"needle new"}})
	f.imp("a", "update-stale", map[string][]string{"stale": {"needle updated stale"}})
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO tombstones VALUES('event','a/hidden','a')"); err != nil {
		t.Fatal(err)
	}
	vectors := refs("p", "q", "gone", "stale", "lag", "hidden")
	r, err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(len(vectors)), vectors, refs("orphan", "previous", "child"))
	if err != nil || r != (HeapStageReceipt{Vectors: 5, Short: 3, Skipped: 1}) {
		t.Fatal(r, err)
	}
	active := full(full(first))
	delta, _, err := f.s.BeginEvidenceDelta(f.ctx, owner, model.BuildRequest{SpaceID: "a", Kind: model.GenerationVector, ExpectedActive: active}, p, e, "test/1")
	if err != nil || delta.ID == "" {
		t.Fatal(delta.ID, err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", delta.ID, active, seal); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM generations WHERE id=?", first); n != 0 {
		t.Fatalf("old vector generation still present: %d", n)
	}
	pub := func(id, alg string) error { return f.s.PublishHeap(f.ctx, owner, "a", id, alg) }
	if err := pub(id, "changed"); err != model.ErrConflict {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("CREATE TRIGGER heap_test_fault BEFORE UPDATE OF state ON heap_generations WHEN NEW.state='published' BEGIN SELECT raise(abort,'injected failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := pub(id, "C8-test"); err == nil {
		t.Fatal("fault did not abort publication")
	}
	if count(t, f.s, "SELECT count(*) FROM heap_active")+count(t, f.s, "SELECT count(*) FROM sleep_receipts") != 0 {
		t.Fatal("partial publication")
	}
	if _, err := f.s.db.Exec("DROP TRIGGER heap_test_fault"); err != nil {
		t.Fatal(err)
	}
	if err := pub(id, "C8-test"); err != nil {
		t.Fatal(err)
	}
	if err := pub(id, "C8-test"); err != nil {
		t.Fatal(err)
	}
	if err := pub(abandoned, "C8-test"); err != model.ErrNotFound {
		t.Fatalf("collected draft: %v", err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_active_members WHERE (event_id='a/child' AND leaf=0 OR event_id='a/previous' AND leaf=1) AND how='attached'"); n != 2 {
		t.Fatal("parent/previous", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_active_members WHERE event_id IN ('a/gone','a/stale','a/hidden','a/new')"); n != 0 {
		t.Fatal("visible", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_active_members WHERE event_id='a/orphan' AND how='unassigned'"); n != 1 {
		t.Fatal("orphan", n)
	}
	tier := func(tier, key string, want int) {
		t.Helper()
		page, err := f.s.Search(f.ctx, owner, model.SearchQuery{SpaceID: "a", Text: key, Limit: 10, Tier: tier})
		if err != nil || len(page.Results) != want {
			t.Fatalf("%s %s: %d %v", tier, key, len(page.Results), err)
		}
	}
	tier("long", "needle", 4)
	for _, k := range []string{"orphan", "new", "stale", "lag"} {
		tier("short", k, 1)
	}
	for range 2 {
		next := f.heapDraft("a", delta.ID)
		if _, err := f.s.StageHeap(f.ctx, owner, "a", next, heapLevels(1), refs("new"), nil); err != nil {
			t.Fatal(err)
		}
		if err := pub(next, "C8-test"); err != nil {
			t.Fatal(err)
		}
	}
	f.reopen()
	tier("short", "new", 1)
	if n := count(t, f.s, "SELECT count(*) FROM heap_generations"); n != 2 {
		t.Fatal("GC", n)
	}
}

func TestHeapForeignDuplicateAndChangedProfile(t *testing.T) {
	f := newFx(t)
	f.imp("a", "aa", map[string][]string{"v": {"needle"}})
	f.imp("b", "bb", map[string][]string{"z": {"foreign"}})
	gen := f.heapVector("a")
	for _, c := range []struct {
		refs []model.SourceRef
		want error
	}{
		{refs("missing", "missing"), model.ErrInvalid},
		{[]model.SourceRef{{EventID: "b/z", Revision: 1}}, model.ErrDenied},
	} {
		id := f.heapDraft("a", gen)
		if _, err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(len(c.refs)), c.refs, nil); err == nil || !errors.Is(err, c.want) {
			t.Fatal(err)
		}
	}
	id := f.heapDraft("a", gen)
	if _, err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(1), refs("v"), nil); err != nil {
		t.Fatal(err)
	}
	m := f.begin("a", model.GenerationVector, f.proj().ID, f.emb(false).ID)
	if err := f.s.PublishGeneration(f.ctx, owner, "a", m.ID, gen, seal(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishHeap(f.ctx, owner, "a", id, "C8-test"); err != model.ErrConflict {
		t.Fatal(err)
	}
}

// Commit a canonical change on the writer after a page has been read. Even
// the next page must reflect the single snapshot fixed before the first page.
func TestHeapSnapshotAcrossPages(t *testing.T) {
	f := newFx(t)
	f.imp("a", "aa", map[string][]string{"a": {"before"}})
	gen := f.heapVector("a")
	_, err := f.s.db.Exec(`WITH RECURSIVE nums(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM nums WHERE n<4100)
	 INSERT INTO events(id,conversation_id,current_revision) SELECT printf('z%04d',n),'conv-a',1 FROM nums ORDER BY n DESC;
	 INSERT INTO session_event_order SELECT id,'conv-a',rowid FROM events WHERE id LIKE 'z%'`)
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	f.s.gate = policy.GateFunc(func(_ context.Context, _ policy.Request) error {
		writes++
		if writes == 2 {
			_, err := f.s.db.Exec("UPDATE events SET current_revision=2 WHERE id='z4100'")
			return err
		}
		return nil
	})
	id := f.heapDraft("a", gen)
	if n := count(t, f.s, `SELECT count(*) FROM (
	 SELECT position,row_number() OVER (ORDER BY event_id) AS expected FROM heap_members WHERE generation=?
	) WHERE position IS NOT expected`, id); n != 0 {
		t.Fatal("cursor positions must follow the frozen input across page boundaries", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_members WHERE generation=? AND event_id='z4100' AND revision=1", id); n != 1 {
		t.Fatal("mixed snapshots", n)
	}
	if n := count(t, f.s, "SELECT current_revision FROM events WHERE id='z4100'"); n != 2 {
		t.Fatal(n)
	}
}

func TestHeapOnlyShortMessages(t *testing.T) {
	f := newFx(t)
	f.imp("a", "a1", map[string][]string{"short": {"hi"}})
	id := f.heapDraft("a", f.heapVector("a"))
	if _, err := f.s.StageHeap(f.ctx, owner, "a", id, [4]heap.Level{}, nil, refs("short")); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishHeap(f.ctx, owner, "a", id, "C8-test"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_active_members WHERE how='unassigned'"); n != 1 {
		t.Fatal(n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM sleep_receipts"); n != 0 {
		t.Fatal(n)
	}
}
