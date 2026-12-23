package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func beliefDoc(t *testing.T, f *fx, ref model.MemoryRef, pid string) model.IndexDocument {
	t.Helper()
	c, err := beliefClosure(f.ctx, f.s.db, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	var body []byte
	if err := f.s.db.QueryRow("SELECT body FROM belief_revisions WHERE belief_id=? AND revision=?", ref.ID, ref.Revision).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var b model.Belief
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	d := model.IndexDocument{Memory: &ref, Roots: c.Roots, ProjectionProfileID: pid, LexicalText: b.Statement, LexicalSHA256: hexSHA(b.Statement), SourceSHA256: hexSHA(b.Statement)}
	d.ID = model.IndexDocumentID(d)
	return d
}

func TestBeliefIndexKindsPersistAndPurge(t *testing.T) {
	for _, kind := range []model.GenerationKind{model.GenerationBeliefLexical, model.GenerationBeliefVector} {
		t.Run(string(kind), func(t *testing.T) {
			f := bfx(t)
			p := f.proj()
			ep := f.emb(true)
			a := mustRemember(t, f, bw("", 0, "needle", model.StatusActive, ev("a/e1")))
			b := mustRemember(t, f, inferred("indirect", a.Ref))
			eid := ""
			if vectorIndexKind(kind) {
				eid = ep.ID
			}
			g := f.begin("a", kind, p.ID, eid)
			if g.MemoryWatermark != 2 {
				t.Fatalf("memory watermark: %+v", g)
			}
			d := beliefDoc(t, f, b.Ref, p.ID)
			if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d, d}); err != nil {
				t.Fatal(err)
			}
			var vectors int64
			if vectorIndexKind(kind) {
				vectors = 1
				if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{d.ID}, [][]float32{{1, 0, 0}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, vectors)); err != nil {
				t.Fatal(err)
			}
			query := func() model.QueryPage {
				var page model.QueryPage
				var err error
				if vectorIndexKind(kind) {
					page, err = f.s.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0, 0}, 10)
				} else {
					page, err = f.s.QueryLexical(f.ctx, owner, "a", g.ID, "indirect", 10)
				}
				if err != nil {
					t.Fatal(err)
				}
				return page
			}
			for i := 0; i < 2; i++ {
				page := query()
				if len(page.Hits) != 1 || page.Hits[0].Memory == nil || *page.Hits[0].Memory != b.Ref || len(page.Hits[0].Spans) != 0 {
					t.Fatalf("target lost: %+v", page)
				}
				f.reopen()
			}
			// Adding a new historical root after indexing expands R1. Purging only
			// index_document_roots would miss the old document when this new root is deleted.
			mustRemember(t, f, bw(a.Ref.ID, 1, "newroot", model.StatusActive, ev("a/e2")))
			if _, err := f.s.DeleteArtifact(f.ctx, owner, "art2"); err != nil {
				t.Fatal(err)
			}
			if page := query(); len(page.Hits) != 0 {
				t.Fatalf("deleted target still searchable: %+v", page)
			}
			for _, table := range []string{"index_documents", "index_document_memory", "index_document_roots"} {
				if n := count(t, f.s, "SELECT count(*) FROM "+table); n != 0 {
					t.Fatalf("%s retains %d rows", table, n)
				}
			}
			f.reopen()
			if page := query(); len(page.Hits) != 0 {
				t.Fatal("reopen restored deleted index")
			}
		})
	}
}

func TestBeliefIndexRejectsIncompleteRootsAndMixedBatch(t *testing.T) {
	f := bfx(t)
	p := f.proj()
	a := mustRemember(t, f, bw("", 0, "first", model.StatusActive, ev("a/e1")))
	b := mustRemember(t, f, bw("", 0, "second", model.StatusActive, ev("a/e2")))
	g := f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	d1, d2 := beliefDoc(t, f, a.Ref, p.ID), beliefDoc(t, f, b.Ref, p.ID)
	d2.Roots = nil
	d2.ID = model.IndexDocumentID(d2)
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d1, d2}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("missing roots accepted: %v", err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_documents"); n != 0 {
		t.Fatal("partial batch escaped transaction")
	}
	source := f.doc("a", "e1", p.ID, "source", 1, textE1)
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d1, source}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("source in belief generation: %v", err)
	}
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("denied")
		}
		return nil
	}))
	// Reopen marks building generations interrupted; use a fresh one for policy proof.
	g = f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d1}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("root policy bypass: %v", err)
	}
}

func TestBeliefIndexWatermarksAndRetirement(t *testing.T) {
	f := bfx(t)
	p := f.proj()
	a := mustRemember(t, f, bw("", 0, "first", model.StatusActive, ev("a/e1")))
	bg := f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	sg := f.begin("a", model.GenerationLexical, p.ID, "")
	d := beliefDoc(t, f, a.Ref, p.ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", bg.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	mustRemember(t, f, bw("", 0, "second", model.StatusActive, ev("a/e2")))
	if err := f.s.PublishGeneration(f.ctx, owner, "a", bg.ID, "", seal(1, 0)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("published changed memory: %v", err)
	}
	if err := f.s.FailGeneration(f.ctx, owner, "a", bg.ID, "memory_changed"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DeleteGeneration(f.ctx, owner, "a", bg.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", sg.ID, "", seal(0, 0)); err != nil {
		t.Fatalf("Remember invalidated source generation: %v", err)
	}
	bg = f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	if err := f.s.PutDocuments(f.ctx, owner, "a", bg.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	// An import by itself does not change the memory projection watermark.
	f.imp("a", "art3", map[string][]string{"e3": {"fresh source"}})
	if err := f.s.PublishGeneration(f.ctx, owner, "a", bg.ID, "", seal(1, 0)); err != nil {
		t.Fatal(err)
	}
	g2 := f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g2.ID, "wrong-active", seal(0, 0)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("CAS bypass: %v", err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g2.ID, bg.ID, seal(0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DeleteGeneration(f.ctx, owner, "a", bg.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_document_memory"); n != 0 {
		t.Fatal("retired target metadata retained")
	}
	if n := count(t, f.s, "SELECT count(*) FROM index_document_roots"); n != 0 {
		t.Fatal("retired roots retained")
	}
}

func TestBeliefIndexPutFaultsAndRootSet(t *testing.T) {
	for _, name := range []string{"stale", "quarantined", "foreign", "extra_root", "wrong_root", "reordered", "digest", "incomplete_closure"} {
		t.Run(name, func(t *testing.T) {
			f := bfx(t)
			p := f.proj()
			a := mustRemember(t, f, bw("", 0, "first", model.StatusActive, ev("a/e1"), span("a/e2", 0, 5)))
			d := beliefDoc(t, f, a.Ref, p.ID)
			space := "a"
			want := model.ErrConflict
			switch name {
			case "stale":
				mustRemember(t, f, bw(a.Ref.ID, 1, "second", model.StatusActive, ev("a/e1")))
			case "quarantined":
				if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
					t.Fatal(err)
				}
				want = model.ErrDeleted
			case "foreign":
				space = "another"
				want = model.ErrDenied
			case "extra_root":
				d.Roots = append(d.Roots, ev("a/e2"))
			case "wrong_root":
				d.Roots[0] = span("a/e1", 1, 3)
			case "reordered":
				d.Roots[0], d.Roots[1] = d.Roots[1], d.Roots[0]
				want = nil
			case "digest":
				d.SourceSHA256 = hexSHA("wrong")
				want = model.ErrInvalid
			case "incomplete_closure":
				tx, err := f.s.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < closureMaxBeliefs; i++ {
					id := fmt.Sprintf("extra-%05d", i)
					if _, err = tx.Exec("INSERT INTO beliefs(id,space_id,current_revision) VALUES(?,?,1)", id, "a"); err != nil {
						t.Fatal(err)
					}
					if _, err = tx.Exec(`INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at) VALUES(?,1,'{}','active','unsupported','fact','unknown','x','2026-01-01T00:00:00Z')`, id); err != nil {
						t.Fatal(err)
					}
					if _, err = tx.Exec("INSERT INTO belief_premises(belief_id,revision,ord,premise_kind,premise_id,premise_revision) VALUES(?,1,?,'belief',?,1)", a.Ref.ID, i, id); err != nil {
						t.Fatal(err)
					}
				}
				if err = tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			d.ID = model.IndexDocumentID(d)
			g := f.begin(space, model.GenerationBeliefLexical, p.ID, "")
			err := f.s.PutDocuments(f.ctx, owner, space, g.ID, []model.IndexDocument{d})
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

func TestBeliefIndexQueryProtectionAndStaleTarget(t *testing.T) {
	f := bfx(t)
	p := f.proj()
	a := mustRemember(t, f, bw("", 0, "needle", model.StatusActive, ev("a/e1")))
	g := f.begin("a", model.GenerationBeliefLexical, p.ID, "")
	d := beliefDoc(t, f, a.Ref, p.ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)); err != nil {
		t.Fatal(err)
	}
	mustRemember(t, f, bw(a.Ref.ID, 1, "new", model.StatusActive, ev("a/e1")))
	page, err := f.s.QueryLexical(f.ctx, owner, "a", g.ID, "needle", 10)
	// A stale index target remains an exact ref; Recall is responsible for currentness.
	if err != nil || len(page.Hits) != 1 || *page.Hits[0].Memory != a.Ref {
		t.Fatalf("exact stale target %+v %v", page, err)
	}
	for _, sql := range []string{"UPDATE beliefs SET quarantined=1 WHERE id=?", "UPDATE beliefs SET quarantined=0,space_id='foreign' WHERE id=?"} {
		if _, err := f.s.db.Exec(sql, a.Ref.ID); err != nil {
			t.Fatal(err)
		}
		page, err = f.s.QueryLexical(f.ctx, owner, "a", g.ID, "needle", 10)
		if err != nil || len(page.Hits) != 0 || page.Examined != 1 {
			t.Fatalf("protected target %+v %v", page, err)
		}
	}
}

func TestBeliefVectorBatchUnknownIDRollsBack(t *testing.T) {
	f := bfx(t)
	p := f.proj()
	ep := f.emb(true)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e1")))
	g := f.begin("a", model.GenerationBeliefVector, p.ID, ep.ID)
	d := beliefDoc(t, f, a.Ref, p.ID)
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	err := f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{d.ID, "unknown"}, [][]float32{{1, 0, 0}, {0, 1, 0}})
	if !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown doc vector: %v", err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM "+vecTable(g.ID)); n != 0 {
		t.Fatal("partial vector batch")
	}
}

func TestBeliefIndexDirectTargetAndRootsPurgeIndependently(t *testing.T) {
	for _, mode := range []string{"new_historical_root", "projection_root_only"} {
		t.Run(mode, func(t *testing.T) {
			f := bfx(t)
			p := f.proj()
			a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e1")))
			g := f.begin("a", model.GenerationBeliefLexical, p.ID, "")
			d := beliefDoc(t, f, a.Ref, p.ID)
			if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
				t.Fatal(err)
			}
			if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 0)); err != nil {
				t.Fatal(err)
			}
			artifact := "art1"
			if mode == "new_historical_root" {
				mustRemember(t, f, bw(a.Ref.ID, 1, "new", model.StatusActive, ev("a/e2")))
				artifact = "art2"
			} else {
				// Deliberately remove canonical edges to prove index-root cleanup does not
				// rely on the independently computed e.Memories set.
				if _, err := f.s.db.Exec("DELETE FROM belief_evidence WHERE belief_id=?", a.Ref.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.s.DeleteArtifact(f.ctx, owner, artifact); err != nil {
				t.Fatal(err)
			}
			if n := count(t, f.s, "SELECT count(*) FROM index_documents WHERE generation_id=?", g.ID); n != 0 {
				t.Fatal("projection text survives purge")
			}
			if n := count(t, f.s, "SELECT count(*) FROM "+ftsTable(g.ID)); n != 0 {
				t.Fatal("FTS survives purge")
			}
		})
	}
}
