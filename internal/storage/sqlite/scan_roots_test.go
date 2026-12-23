package sqlite

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func scanBatches(t *testing.T, f *fx, space string, lim model.ScanLimits) (items []model.BeliefBatchItem, ineligible, skipped int) {
	t.Helper()
	cur := model.BeliefCursor{}
	for n := 0; n < 200; n++ {
		b, err := f.s.ScanBeliefs(f.ctx, owner, space, cur, lim)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, b.Items...)
		ineligible += b.Ineligible
		skipped += b.Skipped
		for _, it := range b.Items {
			if err := it.Validate(); err != nil {
				t.Fatal(err)
			}
		}
		if b.Next == nil {
			return
		}
		cur = *b.Next
	}
	t.Fatal("scan loop")
	return
}

func itemByID(items []model.BeliefBatchItem, id string) *model.BeliefBatchItem {
	for i := range items {
		if items[i].Ref.ID == id {
			return &items[i]
		}
	}
	return nil
}

func TestScanRootsAllRevisionsAndOrdering(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "r1", model.StatusActive, span("a/e2", 0, 5), ev("a/e1"), span("a/e1", 4, 8), span("a/e1", 0, 3)))
	mustRemember(t, f, bw(a.Ref.ID, 1, "r2", model.StatusActive, span("a/e2", 0, 5)))
	items, inel, skipped := scanBatches(t, f, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	it := itemByID(items, a.Ref.ID)
	if it == nil || inel != 0 || skipped != 0 || it.Ref.Revision != 2 {
		t.Fatalf("%+v %d %d", items, inel, skipped)
	}
	want := []model.EvidenceRef{ev("a/e1"), span("a/e1", 0, 3), span("a/e1", 4, 8), span("a/e2", 0, 5)}
	if !reflect.DeepEqual(it.Roots, want) {
		t.Fatalf("roots %s want %s", js(it.Roots), js(want))
	}
	// Revision 1 cited e1 only; head revision 2 cites e2: both appear.
	b := mustRemember(t, f, bw("", 0, "b1", model.StatusActive, span("a/e1", 0, 3)))
	mustRemember(t, f, bw(b.Ref.ID, 1, "b2", model.StatusActive, span("a/e2", 0, 3)))
	items, _, _ = scanBatches(t, f, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	if got := itemByID(items, b.Ref.ID).Roots; !reflect.DeepEqual(got, []model.EvidenceRef{span("a/e1", 0, 3), span("a/e2", 0, 3)}) {
		t.Fatalf("two revisions: %s", js(got))
	}
}

func TestScanRootsPremiseDerived(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "pa", model.StatusActive, span("a/e1", 0, 4)))
	w := inferred("pb", a.Ref)
	w.Evidence = []model.EvidenceRef{span("a/e2", 0, 4)}
	b := mustRemember(t, f, w)
	items, _, _ := scanBatches(t, f, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	want := []model.EvidenceRef{span("a/e1", 0, 4), span("a/e2", 0, 4)}
	if got := itemByID(items, b.Ref.ID).Roots; !reflect.DeepEqual(got, want) {
		t.Fatalf("roots %s", js(got))
	}
}

func TestScanOversizedHasNoRootsAndUnsupportedHasEmptyRoots(t *testing.T) {
	f := bfx(t)
	big := bw("", 0, "big", model.StatusActive, span("a/e1", 0, 10))
	big.Statement = strings.Repeat("g", 3000)
	bigRef := mustRemember(t, f, big).Ref
	u := bw("", 0, "uns", model.StatusCandidate)
	u.Basis = model.BasisUnsupported
	uRef := mustRemember(t, f, u).Ref
	items, inel, skipped := scanBatches(t, f, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1000})
	o := itemByID(items, bigRef.ID)
	if o == nil || !o.Oversized || o.Belief != nil || len(o.Roots) != 0 {
		t.Fatalf("oversized %+v", o)
	}
	n := itemByID(items, uRef.ID)
	if n == nil || n.Belief == nil || len(n.Roots) != 0 || inel != 0 || skipped != 0 {
		t.Fatalf("unsupported %+v inel %d skipped %d", n, inel, skipped)
	}
	if err := (model.BeliefBatchItem{Ref: bigRef, Oversized: true, Roots: []model.EvidenceRef{ev("a/e1")}}).Validate(); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("oversized with roots: %v", err)
	}
	if err := (model.BeliefBatchItem{Ref: uRef, Belief: &model.Belief{ID: uRef.ID, Revision: 1}, Roots: []model.EvidenceRef{{}}}).Validate(); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid root: %v", err)
	}
}

func TestScanIneligibleVersusSkipped(t *testing.T) {
	cases := []struct {
		name       string
		prep       func(t *testing.T, f *fx)
		wantInel   int
		wantSkip   int
		gateDenyE1 bool
	}{
		{"quarantined", func(t *testing.T, f *fx) {
			mustRemember(t, f, bw("", 0, "q", model.StatusActive, span("a/e2", 0, 5)))
			if _, err := f.s.DeleteArtifact(f.ctx, owner, "art2"); err != nil {
				t.Fatal(err)
			}
		}, 1, 0, false},
		{"deleted root not quarantined", func(t *testing.T, f *fx) {
			mustRemember(t, f, bw("", 0, "d", model.StatusActive, span("a/e1", 0, 5)))
			if _, err := f.s.db.Exec("UPDATE events SET deleted=1 WHERE id='a/e1'"); err != nil {
				t.Fatal(err)
			}
		}, 1, 0, false},
		{"missing premise revision", func(t *testing.T, f *fx) {
			a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, span("a/e1", 0, 10)))
			mustRemember(t, f, inferred("b", a.Ref))
			if _, err := f.s.db.Exec("DELETE FROM belief_evidence WHERE belief_id=? AND revision=1", a.Ref.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.db.Exec("DELETE FROM belief_revisions WHERE belief_id=? AND revision=1", a.Ref.ID); err != nil {
				t.Fatal(err)
			}
		}, 1, 0, false}, // a (head row without revision) is not scanned; b is ineligible
		{"gate denied root", func(t *testing.T, f *fx) {
			mustRemember(t, f, bw("", 0, "g", model.StatusActive, span("a/e1", 0, 5)))
		}, 0, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := bfx(t)
			tc.prep(t, f)
			if tc.gateDenyE1 {
				f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
					if r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
						return errors.New("no")
					}
					return nil
				}))
			}
			items, inel, skipped := scanBatches(t, f, "a", model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
			if inel != tc.wantInel || skipped != tc.wantSkip || len(items) != 0 {
				t.Fatalf("items %d ineligible %d skipped %d", len(items), inel, skipped)
			}
		})
	}
}

func TestScanClosureBoundIsSkipped(t *testing.T) {
	f := bfx(t)
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	n := closureMaxBeliefs + 5
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%05d", i)
		tx.Exec("INSERT INTO beliefs(id,space_id,current_revision) VALUES(?,?,1)", id, "a")
		tx.Exec(`INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at) VALUES(?,1,'{}','active','inferred','fact','unknown','x','2026-01-01T00:00:00Z')`, id)
		if i > 0 {
			tx.Exec("INSERT INTO belief_premises(belief_id,revision,ord,premise_kind,premise_id,premise_revision) VALUES(?,1,0,'belief',?,1)", id, fmt.Sprintf("c%05d", i-1))
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b, err := f.s.ScanBeliefs(f.ctx, owner, "a", model.BeliefCursor{AfterBeliefID: fmt.Sprintf("c%05d", n-2)}, model.ScanLimits{MaxItems: 10, MaxBytes: 1 << 20})
	if err != nil || b.Skipped != 1 || b.Ineligible != 0 || len(b.Items) != 0 {
		t.Fatalf("%+v %v", b, err)
	}
}

func TestScanExaminedInvariantAcrossKeysetWalk(t *testing.T) {
	f := bfx(t)
	for i := 0; i < 4; i++ {
		mustRemember(t, f, bw("", 0, fmt.Sprintf("ok%d", i), model.StatusActive, span("a/e1", 0, 5)))
	}
	big := bw("", 0, "big", model.StatusActive, span("a/e1", 0, 10))
	big.Statement = strings.Repeat("g", 3000)
	mustRemember(t, f, big)
	mustRemember(t, f, bw("", 0, "q1", model.StatusActive, span("a/e2", 0, 5)))
	mustRemember(t, f, bw("", 0, "q2", model.StatusActive, ev("a/e2")))
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art2"); err != nil {
		t.Fatal(err)
	}
	mustRemember(t, f, bw("", 0, "late", model.StatusActive, span("a/e1", 0, 2)))
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error { return nil }))
	total := 8
	for _, lim := range []model.ScanLimits{{MaxItems: 1, MaxBytes: 1 << 20}, {MaxItems: 2, MaxBytes: 1200}, {MaxItems: 3, MaxBytes: 1 << 20}} {
		cur := model.BeliefCursor{}
		examined := 0
		for n := 0; n < 100; n++ {
			b, err := f.s.ScanBeliefs(f.ctx, owner, "a", cur, lim)
			if err != nil {
				t.Fatal(err)
			}
			batch := len(b.Items) + b.Ineligible + b.Skipped
			if batch > lim.MaxItems {
				t.Fatalf("%+v: batch examined %d", lim, batch)
			}
			examined += batch
			if b.Next == nil {
				break
			}
			cur = *b.Next
		}
		if examined != total {
			t.Fatalf("%+v: examined %d want %d", lim, examined, total)
		}
	}
}
