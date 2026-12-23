package retrieval_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
)

// The instrumented adapter has the same deterministic fake embedding function
// across builds. Calls, document assignments and persisted bytes are observable.
type reuseFake struct {
	*fake.Embedder
	prep, policy string
	seen         []string
	beforeEmbed  func()
}

func (f *reuseFake) Profile() model.EmbeddingProfile {
	p := f.Embedder.Profile()
	p.DocumentPrep = f.prep
	p.ID = model.EmbeddingProfileID(p)
	return p
}
func (f *reuseFake) DocumentReusePolicy() string { return f.policy }
func (f *reuseFake) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	f.seen = append(f.seen, texts...)
	if f.beforeEmbed != nil {
		f.beforeEmbed()
	}
	return f.Embedder.Embed(ctx, kind, texts)
}

func persistedVectors(t *testing.T, h *harness, gen string) map[string]string {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(h.root, "minerva.db")}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var slot string
	if err := db.QueryRow("SELECT slot FROM evidence_copies WHERE generation_id=?", gen).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT d.id, v.embedding FROM vec_g_"+slot+" v JOIN index_documents d ON d.rowid=v.doc_rowid WHERE d.generation_id=?", slot)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var id string
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			t.Fatal(err)
		}
		result[id] = string(b)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestEvidenceReuseExactInputsAndColdRebuild(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 1, func(int) string { return "identical" })
	f := &reuseFake{Embedder: fake.New(), policy: "runes=4095/trunc=8192", prep: "passage: "}
	engine := retrieval.New(h.store, h.service, f)
	build := func(active string) model.GenerationManifest {
		t.Helper()
		f.seen = nil
		g, err := engine.Build(context.Background(), owner, model.BuildRequest{Kind: model.GenerationVector, SpaceID: "personal", ExpectedActive: active})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	old := build("")
	idle := build(old.ID)
	if !idle.Unchanged || idle.ID != old.ID || len(f.seen) != 0 {
		t.Fatal("empty pass did work")
	}
	h.importLinearEvents(t, 3, func(i int) string {
		if i == 2 {
			return "new"
		}
		return "identical"
	})
	updated := build(old.ID)
	if updated.ID == old.ID || updated.ReusedVectors != *updated.Documents-1 || !reflect.DeepEqual(f.seen, []string{"passage: new"}) {
		t.Fatalf("mixed build: %+v %v", updated, f.seen)
	}
	want := persistedVectors(t, h, updated.ID)
	// Change the input acceptance policy, keeping the model and data fixed.
	f.policy = "runes=4000/trunc=4096"
	full := build(updated.ID)
	if full.Unchanged || full.ReusedVectors != 0 || int64(len(f.seen)) != *full.Documents || int64(len(want)) != *full.Documents || !reflect.DeepEqual(want, persistedVectors(t, h, full.ID)) {
		t.Fatal("reused document/vector bytes differ from full rebuild or policy change did not rebuild")
	}
	f.prep = "other: "
	if changed := build(full.ID); changed.ReusedVectors != 0 || int64(len(f.seen)) != *changed.Documents {
		t.Fatal("changed profile reused old inputs")
	}
}

func TestEvidenceReuseDeleteAndCompetingPublish(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	old := h.build(t, model.GenerationVector)
	ref, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, err := h.service.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
	if err != nil {
		t.Fatal(err)
	}
	h.importLinearEvents(t, 1, func(int) string { return "survivor" })
	f := &reuseFake{Embedder: fake.New(), policy: fake.New().DocumentReusePolicy()}
	engine := retrieval.New(h.store, h.service, f)
	req := model.BuildRequest{Kind: model.GenerationVector, SpaceID: "personal", ExpectedActive: old.ID}
	cancelled, stop := context.WithCancel(ctx)
	f.beforeEmbed = stop
	g, err := engine.Build(cancelled, owner, req)
	if !errors.Is(err, context.Canceled) || g.State != model.GenerationFailed {
		t.Fatalf("interrupted build: %+v %v", g, err)
	}
	winner := ""
	f.beforeEmbed = func() {
		win, err := h.engine.Build(ctx, owner, req)
		if err != nil {
			t.Fatal(err)
		}
		winner = win.ID
	}
	g, err = engine.Build(ctx, owner, req)
	if !errors.Is(err, model.ErrConflict) || g.State != model.GenerationFailed {
		t.Fatalf("stale publication succeeded: %+v %v", g, err)
	}
	current, err := h.store.ActiveGeneration(ctx, owner, "personal", model.GenerationVector)
	if err != nil || current.ID != winner {
		t.Fatalf("losing generation replaced winner: %+v %v", current, err)
	}
	if _, err = h.service.DeleteArtifact(ctx, owner, ev.ArtifactID); err != nil {
		t.Fatal(err)
	}
	req.ExpectedActive = winner
	f.beforeEmbed = nil
	f.seen = nil
	g, err = engine.Build(ctx, owner, req)
	if err != nil || g.Unchanged || g.Documents == nil || *g.Documents != 1 || g.ReusedVectors != 1 || len(f.seen) != 0 {
		t.Fatalf("delete refresh: %+v %v", g, err)
	}
}

// The fetched bytes use the same shape/norm checks as fresh adapter output.
func TestEvidenceReuseRejectsInvalidStoredVector(t *testing.T) {
	h := newHarness(t)
	old := h.build(t, model.GenerationVector)
	u := url.URL{Scheme: "file", Path: filepath.Join(h.root, "minerva.db")}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec("UPDATE vec_g_"+old.ID+" SET embedding=zeroblob(256) WHERE doc_rowid=(SELECT min(rowid) FROM index_documents WHERE generation_id=?)", old.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.importLinearEvents(t, 1, func(int) string { return "fresh input" })
	g, err := h.engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, ExpectedActive: old.ID})
	if !errors.Is(err, model.ErrInvalid) || g.State != model.GenerationFailed {
		t.Fatalf("invalid cached vector accepted: %+v %v", g, err)
	}
}
