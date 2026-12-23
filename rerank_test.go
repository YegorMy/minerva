package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/rerank"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

type revokingReranker struct {
	rerank.Reranker
	revoke func()
	calls  int
}

func (r *revokingReranker) Rerank(ctx context.Context, q string, docs []string) ([]float64, model.RerankUsage, error) {
	r.calls++
	scores, usage, err := r.Reranker.Rerank(ctx, q, docs)
	r.revoke()
	return scores, usage, err
}

func TestRootRerankReaderAndStoreShareHostGate(t *testing.T) {
	deny := false
	em := fake.New()
	rr := &revokingReranker{Reranker: rrfake.New(), revoke: func() { deny = true }}
	p := model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	s, auth := evidenceService(t, minerva.WithEmbedder(em), minerva.WithReranker(rr, p), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})))
	ctx := context.Background()
	if _, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector}); err != nil {
		t.Fatal(err)
	}
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок", Strategy: model.StrategyDenseRerankV1}
	out, err := s.SearchEvidence(ctx, auth, req)
	if err != nil || len(out.Hits) != 0 || rr.calls != 1 || out.Coverage.Rerank.PostFiltered != out.Coverage.Rerank.CandidatesSubmitted || out.Coverage.Rerank.PostFiltered == 0 {
		t.Fatalf("post-call gate mismatch: %+v %v", out, err)
	}
	out, err = s.SearchEvidence(ctx, auth, req)
	if err != nil || len(out.Hits) != 0 || rr.calls != 1 || out.Coverage.Rerank.DroppedDenied == 0 || out.Coverage.Rerank.CandidatesSubmitted != 0 {
		t.Fatalf("pre-call gate mismatch: %+v %v", out, err)
	}
}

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
