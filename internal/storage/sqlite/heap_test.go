package sqlite

import (
	"testing"

	"aluna/minerva/internal/heap"
	"aluna/minerva/model"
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
	if err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(1), []model.SourceRef{{EventID: "a/later", Revision: 1}}); err != model.ErrConflict {
		t.Fatal(err)
	}
	f.reopen()
	if n := count(t, f.s, "SELECT count(*) FROM heap_active"); n != 0 {
		t.Fatal(n)
	}
	id = f.heapDraft("a", gen)
	if err := f.s.StageHeap(f.ctx, owner, "b", id, heapLevels(1), []model.SourceRef{{EventID: "a/one", Revision: 1}}); err != model.ErrConflict {
		t.Fatal(err)
	}
	if err := f.s.StageHeap(f.ctx, owner, "a", id, heapLevels(1), []model.SourceRef{{EventID: "a/one", Revision: 1}}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_nodes WHERE generation=? AND (parent=0 OR level=4 AND parent IS NULL)", id); n != 4 {
		t.Fatal(n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_members WHERE generation=? AND how='vector' AND leaf=0", id); n != 1 {
		t.Fatal(n)
	}
}
