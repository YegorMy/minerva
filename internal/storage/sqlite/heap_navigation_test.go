package sqlite

import (
	"context"
	"errors"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func TestHeapNavigationPagesAndExactPaths(t *testing.T) {
	f := newFx(t)
	for _, k := range []string{"a", "b", "c", "d", "other"} {
		f.imp("a", "art-"+k, map[string][]string{k: {"original " + k}})
	}
	gen := f.heapVector("a")
	id := f.heapDraft("a", gen)
	l := heapLevels(2)
	l[0].Membership = []int{0, 0, 1, 1}
	if _, err := f.s.StageHeap(f.ctx, owner, "a", id, l, refs("a", "b", "c", "d"), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishHeap(f.ctx, owner, "a", id, "C8-test"); err != nil {
		t.Fatal(err)
	}
	zero := 0
	leaf := model.HeapBrowseRequest{SpaceID: "a", Level: 1, Node: &zero, Limit: 1, MaxBytes: 4}
	page := func(r model.HeapBrowseRequest) model.HeapPage {
		t.Helper()
		p, err := f.s.BrowseHeap(f.ctx, owner, r, r.Node != nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := page(model.HeapBrowseRequest{SpaceID: "a", Level: 1, Limit: 1}); len(p.Nodes) != 1 || p.Next == nil || p.Nodes[0].Size != 2 {
		t.Fatal(p)
	}
	if p := page(model.HeapBrowseRequest{SpaceID: "a", Level: 3, Node: &zero}); len(p.Nodes) != 1 || len(p.Examples) != 1 || p.Node.Size != 4 {
		t.Fatal(p)
	}
	one := page(leaf)
	if len(one.Examples) != 1 || one.Examples[0].Ref.EventID != "a/a" || one.Examples[0].Parts[0].Text != "orig" || one.Next == nil {
		t.Fatal(one)
	}
	leaf.Cursor = one.Next
	two := page(leaf)
	if len(two.Examples) != 1 || two.Examples[0].Ref.EventID != "a/b" || two.Next != nil {
		t.Fatal(two)
	}
	path := model.HeapPathRequest{SpaceID: "a", Source: refs("b")[0]}
	p, err := f.s.HeapPath(f.ctx, owner, path)
	if err != nil || len(p.Nodes) != 4 || p.Nodes[0].Level != 1 || p.Nodes[3].Level != 4 {
		t.Fatal(p, err)
	}
	// Even if a stored member is erased, its cursor advances past the hidden candidate.
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art-a"); err != nil {
		t.Fatal(err)
	}
	leaf.Cursor = nil
	hidden := page(leaf)
	if len(hidden.Examples) != 0 || hidden.Next == nil {
		t.Fatal(hidden)
	}
	path.Source = refs("a")[0]
	if _, err = f.s.HeapPath(f.ctx, owner, path); !errors.Is(err, model.ErrDeleted) {
		t.Fatal(err)
	}
	path.Source = refs("other")[0]
	p, err = f.s.HeapPath(f.ctx, owner, path)
	if err != nil || p.Status != "unassigned" {
		t.Fatal(p, err)
	}
	f.imp("a", "after", map[string][]string{"after": {"late"}})
	path.Source = refs("after")[0]
	p, err = f.s.HeapPath(f.ctx, owner, path)
	if err != nil || p.Status != "outside_snapshot" {
		t.Fatal(p, err)
	}
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.ObjectID == "a/b" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})
	leaf.Cursor = hidden.Next
	if p := page(leaf); len(p.Examples) != 0 {
		t.Fatal("denied example", p)
	}
	f.s.gate = nil
	other := f.heapDraft("a", gen)
	if _, err := f.s.StageHeap(f.ctx, owner, "a", other, heapLevels(1), refs("b"), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishHeap(f.ctx, owner, "a", other, "C8-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.BrowseHeap(f.ctx, owner, leaf, true); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
}
