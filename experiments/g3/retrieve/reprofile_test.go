package retrieve_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
)

type deltaEmbedder struct{ embed.Embedder }

func (e deltaEmbedder) Profile() model.EmbeddingProfile {
	p := e.Embedder.Profile()
	p.ModelRevision = "sol-delta-alternate"
	p.ID = model.EmbeddingProfileID(p)
	return p
}

func TestBuildReprofilesExistingGeneration(t *testing.T) {
	c := newCell(t, rawKey, "", 0, false)
	c.svc.Close()
	c.b.Embedder = deltaEmbedder{c.b.Embedder}
	c.b.Embedding = store.ProfilePin{ID: c.b.Embedder.Profile().ID, SettingsSHA: ident.HashBytes([]byte("new-embedding-config"))}
	c.b.Search = retrieve.DefaultH1().SearchProfile(c.b.Embedder.Profile().ID, c.b.Rerank.Profile().ID)
	svc, err := store.Open(context.Background(), c.b)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	id, err := store.Build(context.Background(), svc, c.b, c.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(context.Background(), svc, c.b, id); err != nil {
		t.Fatal(err)
	}
	g, err := svc.ActiveEvidenceGeneration(context.Background(), c.b.Auth, c.b.SpaceID, model.GenerationVector)
	if err != nil {
		t.Fatal(err)
	}
	if g.EmbeddingProfileID != c.b.Embedding.ID {
		t.Error("Build and Verify accepted an old generation with a different embedding profile")
	}
	if id.Evidence.ID == c.id.Evidence.ID {
		t.Error("Build reused old generation after changing embedding profile")
	}
	if _, err := retrieve.Retrieve(context.Background(), svc, retrieve.DefaultH1(), c.b, id, c.key, qZimorodok); err != nil {
		t.Errorf("newly built verified identity cannot retrieve: %v", err)
	}
}

func TestStateDoesNotEraseCorruption(t *testing.T) {
	root := t.TempDir()
	f := retrieve.RetrievalFailure{TaskID: "raw/q001", Question: "q001", Code: ident.CodeRetrievalFailed, Route: "search"}
	if err := retrieve.SaveFailure(root, f); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private/retrieval/raw--q001/failure.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := retrieve.LoadFailure(root, f.TaskID); err == nil {
		t.Fatal("corruption was not detected by loader")
	}
	if state, err := retrieve.StateOf(root, f.TaskID); err == nil || state == retrieve.TaskUnrun {
		t.Error("known failed task with corrupt outcome became unrun")
	}
	if err := os.Mkdir(filepath.Join(root, "private/retrieval/raw--q002"), 0700); err != nil {
		t.Fatal(err)
	}
	if state, err := retrieve.StateOf(root, "raw/q002"); err == nil || state == retrieve.TaskUnrun {
		t.Error("incomplete published task directory became unrun")
	}
	if state, err := retrieve.StateOf(root, "raw/q003"); err != nil || state != retrieve.TaskUnrun {
		t.Errorf("absent task got %s %v", state, err)
	}
}

func TestServiceRuntimeMustMatchFrozenBinding(t *testing.T) {
	c := newCell(t, rawKey, "", 0, false)
	c.svc.Close()
	changed := c.b
	changed.Rerank = changedProfile{changed.Rerank}
	changed.Reranker = store.ProfilePin{ID: changed.Rerank.Profile().ID, SettingsSHA: ident.HashBytes([]byte("other"))}
	changed.Search = retrieve.DefaultH1().SearchProfile(changed.Embedder.Profile().ID, changed.Rerank.Profile().ID)
	svc, err := store.Open(context.Background(), changed)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	// The independently supplied service is real, while the binding remains frozen.
	got, err := retrieve.Retrieve(context.Background(), svc, retrieve.DefaultH1(), c.b, c.id, c.key, qZimorodok)
	if err == nil {
		t.Errorf("different live reranker accepted with old binding: %d items", len(got.Raw))
	}
}
