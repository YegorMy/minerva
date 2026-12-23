package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestRAMCosineMatchesSQLite(t *testing.T) {
	f := newFx(t)
	rng := rand.New(rand.NewSource(74))
	for _, dimensions := range []int{3, 1024} {
		for sample := 0; sample < 32; sample++ {
			a, b := make([]float32, dimensions), make([]float32, dimensions)
			for i := range a {
				a[i], b[i] = float32(rng.NormFloat64()), float32(rng.NormFloat64()*3)
			}
			if sample == 0 { // nearly unit length is not exactly unit length
				a[0], b[0] = 1.0005, 0.9995
				for i := 1; i < dimensions; i++ {
					a[i], b[i] = 0, 0
				}
			}
			var want float64
			if err := f.s.db.QueryRow("SELECT vec_distance_cosine(?,?)", encodeVec(a), encodeVec(b)).Scan(&want); err != nil {
				t.Fatal(err)
			}
			got := cosineDistance(a, b, cosineNorm(a), cosineNorm(b))
			if float64(got) != want {
				t.Fatalf("dim%d sample%d: got %.12g want %.12g", dimensions, sample, got, want)
			}
		}
	}
}

func TestRAMVectorsMatchSQLAndReopenAfterPurge(t *testing.T) {
	f := bfx(t)
	p, ep := f.proj(), f.emb(false)
	const n = 600 // larger than the engine's 512 candidates
	gens := make([]model.GenerationManifest, 0, 2)
	for _, kind := range []model.GenerationKind{model.GenerationVector, model.GenerationBeliefVector} {
		var docs []model.IndexDocument
		var ids []string
		var vectors [][]float32
		for i := 0; i < n; i++ {
			label := fmt.Sprintf("vector-%04d", i)
			var d model.IndexDocument
			if kind == model.GenerationBeliefVector {
				b := mustRemember(t, f, bw("", 0, label, model.StatusActive, ev("a/e1")))
				d = beliefDoc(t, f, b.Ref, p.ID)
			} else {
				d = f.doc("a", "e1", p.ID, textE1, 1, label)
			}
			docs, ids = append(docs, d), append(ids, d.ID)
			angle := float64(i+1) * math.Pi / float64(n+1)
			vectors = append(vectors, []float32{float32(3 * math.Cos(angle)), float32(3 * math.Sin(angle)), 0.2})
		}
		g := f.begin("a", kind, p.ID, ep.ID)
		if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, ids, vectors); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(n, n)); err != nil {
			t.Fatal(err)
		}
		gens = append(gens, g)
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ram, err := ro.ContentRuntime(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	baselineRO, err := OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := baselineRO.ContentStore(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer baseline.Close()
	for _, g := range gens {
		for _, query := range [][]float32{{2, 0.1, 0.3}, {-1, 0.4, 0.2}} {
			for _, k := range []int{1, 7, 512, 700} {
				want, err := baseline.QueryVectors(f.ctx, owner, "a", g.ID, query, k)
				if err != nil {
					t.Fatal(err)
				}
				got, err := ram.QueryVectors(f.ctx, owner, "a", g.ID, query, k)
				if err != nil || !reflect.DeepEqual(want, got) {
					t.Fatalf("%s k%d parity: %v", g.Kind, k, err)
				}
			}
		}
		if _, err := ram.QueryVectors(f.ctx, owner, "other", g.ID, []float32{1, 0, 0}, 1); err == nil {
			t.Fatal("cross-space generation accepted")
		}
		if _, err := ram.QueryVectors(f.ctx, model.Auth{Principal: "other"}, "a", g.ID, []float32{1, 0, 0}, 1); err == nil {
			t.Fatal("nonowner accepted")
		}
	}
	// Both whole matrices coexist, with one slot per kind. Permissions are read
	// again even after the belief matrix has been loaded.
	for _, g := range ram.vectorRAM.slots {
		if g == nil || len(g.ids) != n || len(g.vectors) != n*3 {
			t.Fatal("whole generation missing")
		}
	}
	ram.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})
	page, err := ram.QueryVectors(f.ctx, owner, "a", gens[1].ID, []float32{1, 0, 0}, 7)
	if err != nil || len(page.Hits) != 0 {
		t.Fatalf("cached permission %+v %v", page, err)
	}
	if err := ram.Close(); err != nil {
		t.Fatal(err)
	}
	if ram.vectorRAM != nil {
		t.Fatal("Close retained matrix")
	}
	baseline.Close()
	f.open()
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err = OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ram, err = ro.ContentRuntime(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gens {
		page, err := ram.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0, 0}, 512)
		if err != nil || len(page.Hits) != 0 || !page.Exhausted {
			t.Fatalf("purged %+v %v", page, err)
		}
	}
}

func TestRAMTiesPinnedGenerationAndCancellation(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e": {"text"}})
	p, ep := f.proj(), f.emb(true)
	var gens []model.GenerationManifest
	active := ""
	for generation := 0; generation < 2; generation++ {
		g := f.begin("a", model.GenerationVector, p.ID, ep.ID)
		var docs []model.IndexDocument
		var ids []string
		for i := 0; i < 3; i++ {
			d := f.doc("a", "e", p.ID, "text", 1, fmt.Sprintf("g%d-d%d", generation, i))
			docs = append(docs, d)
			ids = append(ids, d.ID)
		}
		if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, docs); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, ids, [][]float32{{1, 0, 0}, {1, 0, 0}, {1, 0, 0}}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, active, seal(3, 3)); err != nil {
			t.Fatal(err)
		}
		active = g.ID
		gens = append(gens, g)
	}
	f.s.Close()
	ro, err := OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ram, err := ro.ContentRuntime(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Query the retired generation explicitly after the active one. Ties at k
	// are unspecified in vec0; RAM deterministically takes the smallest rowids.
	for _, g := range []model.GenerationManifest{gens[1], gens[0], gens[1]} {
		var want string
		if err := ram.db.QueryRow("SELECT id FROM index_documents WHERE generation_id=? ORDER BY rowid LIMIT 1", g.ID).Scan(&want); err != nil {
			t.Fatal(err)
		}
		page, err := ram.QueryVectors(f.ctx, owner, "a", g.ID, []float32{1, 0, 0}, 1)
		if err != nil || len(page.Hits) != 1 || page.Hits[0].DocID != want {
			t.Fatalf("tie/pin %+v %v", page, err)
		}
		all, err := sqlVectorIDs(f.ctx, ram.db, g.ID, []float32{1, 0, 0}, 3, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		cached := ram.vectorRAM.slots[0]
		ids, err := ram.ramVectorIDs(f.ctx, ram.db, "a", g, ep, []float32{1, 0, 0}, 3)
		if err != nil || !reflect.DeepEqual(all, ids) || cached != ram.vectorRAM.slots[0] {
			t.Fatalf("all ties %v %v %v", all, ids, err)
		}
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, err := ram.QueryVectors(ctx, owner, "a", gens[1].ID, []float32{1, 0, 0}, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	status, err := OpenReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer status.Close()
	if _, err := status.ContentRuntime(f.ctx); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("unlocked runtime accepted: %v", err)
	}
}

func TestRAMKeepsL2OnSQL(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art", map[string][]string{"e": {"text"}})
	p, ep := f.proj(), f.emb(false)
	ep.Metric = "l2"
	ep.ID = model.EmbeddingProfileID(ep)
	if err := f.s.PutEmbeddingProfile(f.ctx, owner, ep); err != nil {
		t.Fatal(err)
	}
	g := f.begin("a", model.GenerationVector, p.ID, ep.ID)
	d := f.doc("a", "e", p.ID, "text", 1, "text")
	if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{d}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PutVectors(f.ctx, owner, "a", g.ID, []string{d.ID}, [][]float32{{0, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(1, 1)); err != nil {
		t.Fatal(err)
	}
	want, err := f.s.QueryVectors(f.ctx, owner, "a", g.ID, []float32{0, 0, 0}, 3)
	if err != nil {
		t.Fatal(err)
	}
	f.s.Close()
	ro, err := OpenContentReadOnly(f.ctx, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ram, err := ro.ContentRuntime(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ram.QueryVectors(f.ctx, owner, "a", g.ID, []float32{0, 0, 0}, 3)
	if err != nil || !reflect.DeepEqual(want, got) || ram.vectorRAM.slots[0] != nil {
		t.Fatalf("L2 %+v %v", got, err)
	}
}
