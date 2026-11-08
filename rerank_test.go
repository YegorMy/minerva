package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva"
	"aluna/minerva/embed/fake"
	"aluna/minerva/model"
	rrfake "aluna/minerva/rerank/fake"
)

func TestRootRerankBindingAndAutoUnchanged(t *testing.T) {
	em, rr := fake.New(), rrfake.New()
	p := model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	var spans []model.SpanRef
	s, auth := evidenceService(t, minerva.WithReranker(rr, p), minerva.WithEmbedder(em), minerva.WithRerankObserver(func(v []model.SpanRef) { spans = v }))
	ctx := context.Background()
	if _, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector}); err != nil {
		t.Fatal(err)
	}
	r, err := s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок", Strategy: model.StrategyDenseRerankV1})
	if err != nil || r.Status != "matches" || len(spans) != len(r.Hits) || r.Coverage.SearchProfileID != model.SearchProfileID(p) {
		t.Fatalf("binding: %+v %v", r, err)
	}
	spans = nil
	r, err = s.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
	if err != nil || r.Coverage.Strategy != model.StrategyDenseOnlyV1 || r.Coverage.Rerank != nil || spans != nil {
		t.Fatalf("auto invoked reranker: %+v %v", r, err)
	}
}

func TestRootRerankInvalidBindingDoesNotOpenStorage(t *testing.T) {
	em, rr := fake.New(), rrfake.New()
	p := model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	bad := p
	bad.RerankerProfileID = bad.EmbeddingProfileID
	for _, opts := range [][]minerva.Option{
		{minerva.WithReranker(rr, p)},
		{minerva.WithReranker(rr, bad), minerva.WithEmbedder(em)},
		{minerva.WithRerankObserver(func([]model.SpanRef) {})},
	} {
		dir := filepath.Join(t.TempDir(), "unopened")
		if s, err := minerva.Open(context.Background(), dir, opts...); err == nil {
			s.Close()
			t.Fatal("invalid binding accepted")
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("invalid binding created storage: %v", err)
		}
	}
}
