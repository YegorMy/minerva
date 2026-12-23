package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestHeapTermsIncludeAttachedAndRequireCurrentWitness(t *testing.T) {
	f := newFx(t)
	for _, p := range [][2]string{{"aa", "общий яблоко груша повторы повторы повторы"}, {"ab", "общий яблоко"}, {"ac", "общий груша"}, {"ba", "общий лодка мотор"}, {"bb", "общий лодка мотор"}} {
		f.imp("a", "art-"+p[0], map[string][]string{p[0]: {p[1]}})
	}
	gen := f.heapDraft("a", f.heapVector("a"))
	levels := heapLevels(2)
	levels[0].Membership = []int{0, 0, 1, 1}
	if _, err := f.s.StageHeap(f.ctx, owner, "a", gen, levels, refs("aa", "ab", "ba", "bb"), refs("ac")); err != nil {
		t.Fatal(err)
	}
	if err := f.s.BuildHeapLabels(f.ctx, owner, "a", gen); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishHeap(f.ctx, owner, "a", gen, "C8-test"); err != nil {
		t.Fatal(err)
	}
	read := func(node int) []string {
		t.Helper()
		terms, err := f.s.heapTerms(f.ctx, owner, "a", gen, 1, node)
		if err != nil {
			t.Fatal(err)
		}
		return terms
	}
	if got := read(0); !slices.Equal(got, []string{"груша", "яблоко"}) {
		t.Fatal(got)
	}
	if got := read(1); !slices.Equal(got, []string{"лодка", "мотор"}) {
		t.Fatal(got)
	}
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.ObjectID == "a/aa" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})
	if got := read(0); len(got) != 0 {
		t.Fatal("hidden witness", got)
	}
	f.s.gate = nil
	f.imp("a", "aa-rev", map[string][]string{"aa": {"общий"}})
	if got := read(0); len(got) != 0 {
		t.Fatal("stale witness", got)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art-ba"); err != nil {
		t.Fatal(err)
	}
	if got := read(1); len(got) != 0 {
		t.Fatal("erased witness", got)
	}
	if n := count(t, f.s, "SELECT count(*) FROM heap_node_terms WHERE event_id='a/ba'"); n != 0 {
		t.Fatal("erased term retained", n)
	}
}
