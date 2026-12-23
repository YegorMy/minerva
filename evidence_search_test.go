package minerva_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
)

const evidenceConv = `[{"conversation_id":"conv-ev","title":"t","current_node":"n2","mapping":{
"root":{"id":"root","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":10,"content":{"content_type":"text","parts":["вопрос про зимородок на реке"]}},"parent":"root","children":["n2"]},
"n2":{"id":"n2","message":{"id":"m2","author":{"role":"assistant"},"create_time":11,"content":{"content_type":"text","parts":["ответ про погоду"]}},"parent":"n1","children":[]}}}]`

func evidenceService(t *testing.T, opts ...minerva.Option) (*minerva.Service, model.Auth) {
	t.Helper()
	dir := t.TempDir()
	export := filepath.Join(dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"conversations.json": evidenceConv, "chat.html": "<html>", "user.json": "{}"} {
		if err := os.WriteFile(filepath.Join(export, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	s, err := minerva.Open(ctx, filepath.Join(dir, "data"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if _, err := s.ImportPath(ctx, auth, "chatgpt", "chatgpt-web", "personal", export); err != nil {
		t.Fatal(err)
	}
	return s, auth
}

func routeStatus(r model.SearchEvidenceResult, name string) string {
	for _, rt := range r.Coverage.Routes {
		if rt.Name == name {
			return rt.Status
		}
	}
	return "absent"
}

func TestEvidenceSearchLexicalWithoutEmbedder(t *testing.T) {
	ctx := context.Background()
	s, auth := evidenceService(t)
	gen, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical})
	if err != nil || gen.State != model.GenerationReady {
		t.Fatalf("build: %v %+v", err, gen)
	}
	r, err := s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
	if err != nil || r.Status != "matches" || len(r.Hits) == 0 {
		t.Fatalf("search: %v %+v", err, r)
	}
	for _, h := range r.Hits {
		if len(h.Spans) == 0 {
			t.Fatal("hit without spans")
		}
		for _, sp := range h.Spans {
			q, err := s.OpenSpan(ctx, auth, sp)
			if err != nil || !strings.Contains(strings.ToLower(q.Text), "зимородок") {
				t.Fatalf("span quote: %v %q", err, q.Text)
			}
		}
	}
	if got := routeStatus(r, "vector"); got == "ok" || got == "absent" {
		t.Fatalf("vector route should be unavailable, got %q: %+v", got, r.Coverage.Routes)
	}
	if _, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector}); err == nil {
		t.Fatal("vector build without embedder must fail")
	}
}

func TestEvidenceSearchVectorWithEmbedder(t *testing.T) {
	ctx := context.Background()
	s, auth := evidenceService(t, minerva.WithEmbedder(fake.New()))
	for _, k := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		gen, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: k})
		if err != nil || gen.State != model.GenerationReady {
			t.Fatalf("build %s: %v %+v", k, err, gen)
		}
	}
	r, err := s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
	if err != nil || len(r.Hits) == 0 {
		t.Fatalf("search: %v %+v", err, r)
	}
	if routeStatus(r, "vector") == "absent" {
		t.Fatalf("vector route missing: %+v", r.Coverage.Routes)
	}
	found := false
	for _, h := range r.Hits {
		for _, name := range h.Routes {
			if name == "vector" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no hit with vector provenance: %+v", r.Hits)
	}
}

func TestEvidenceSearchRejectsProviderFilter(t *testing.T) {
	s, auth := evidenceService(t)
	_, err := s.SearchEvidence(context.Background(), auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок", Provider: "chatgpt"})
	if !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

func TestEvidenceBuildRequiresOwner(t *testing.T) {
	s, _ := evidenceService(t)
	_, err := s.BuildEvidenceIndex(context.Background(), model.Auth{Principal: "guest", Writable: true}, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical})
	if err == nil {
		t.Fatal("non-owner build must fail")
	}
}

func TestWithEmbedderNilFailsOpen(t *testing.T) {
	if _, err := minerva.Open(context.Background(), filepath.Join(t.TempDir(), "data"), minerva.WithEmbedder(nil)); err == nil {
		t.Fatal("nil embedder must fail Open")
	}
}

func TestPlanEvidenceIndexPinsBuild(t *testing.T) {
	ctx := context.Background()
	s, auth := evidenceService(t, minerva.WithEmbedder(fake.New()))
	m, err := s.PlanEvidenceIndex(ctx, auth, "personal", model.ProjectionProfile{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil || m.SHA256 == "" || m.Chunks == 0 || m.SpaceID != "personal" {
		t.Fatalf("manifest: %v %+v", err, m)
	}
	r, err := s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
	if err == nil && routeStatus(r, "lexical") == "ok" {
		t.Fatalf("planning must not create a ready lexical route: %+v", r.Coverage.Routes)
	}
	for _, k := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		gen, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: k, ExpectedManifestSHA256: m.SHA256})
		if err != nil || gen.State != model.GenerationReady {
			t.Fatalf("pinned build %s: %v %+v", k, err, gen)
		}
	}
	zeros := strings.Repeat("0", 64)
	_, err = s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical, ExpectedManifestSHA256: zeros})
	if !errors.Is(err, model.ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
	r, err = s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
	if err != nil || len(r.Hits) == 0 {
		t.Fatalf("search after refused build: %v %+v", err, r)
	}
	_, err = s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical, ExpectedManifestSHA256: "ABC"})
	if !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	if _, err := s.PlanEvidenceIndex(ctx, model.Auth{Principal: "guest", Writable: true}, "personal", model.ProjectionProfile{}); err == nil {
		t.Fatal("non-owner plan must fail")
	}
}

func TestActiveEvidenceGenerationRoot(t *testing.T) {
	ctx := context.Background()
	s, auth := evidenceService(t)
	if _, err := s.ActiveEvidenceGeneration(ctx, auth, "personal", model.GenerationLexical); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	gen, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ActiveEvidenceGeneration(ctx, auth, "personal", model.GenerationLexical)
	if err != nil || got.ID != gen.ID {
		t.Fatalf("got %+v %v want %s", got, err, gen.ID)
	}
	if _, err := s.ActiveEvidenceGeneration(ctx, auth, "personal", model.GenerationVector); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("vector: %v", err)
	}
}
