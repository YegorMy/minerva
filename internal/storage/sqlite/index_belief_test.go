package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/policy"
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
