package minerva_test

import (
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

func TestPublicBeliefVectorBuildAndRecall(t *testing.T) {
	ctx := context.Background()
	s, auth := evidenceService(t, minerva.WithEmbedder(fake.New()))
	receipt, err := s.Remember(ctx, auth, model.BeliefWrite{SpaceID: "personal", RequestID: "belief", Statement: "editor uses a dark theme", RecordKind: model.RecordPreference, Basis: model.BasisUnsupported, Status: model.StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.BuildBeliefIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector})
	if err != nil || g.State != model.GenerationReady {
		t.Fatalf("build %+v %v", g, err)
	}
	reader := model.Auth{Principal: "reader", Spaces: []string{"personal"}}
	r, err := s.Recall(ctx, reader, model.RecallRequest{SpaceID: "personal", Queries: []string{"editor theme"}})
	if err != nil || r.Status != "matches" || len(r.Items) != 1 || r.Items[0].Ref != receipt.Ref || r.Coverage.Strategy != model.StrategyDenseOnlyV1 || len(r.Items[0].Routes) != 1 || r.Items[0].Routes[0] != "vector" {
		t.Fatalf("public recall %+v %v", r, err)
	}
	if _, err := s.BuildBeliefIndex(ctx, reader, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("reader build: %v", err)
	}
	if _, err := s.Recall(ctx, model.Auth{Principal: "foreign", Spaces: []string{"other"}}, model.RecallRequest{SpaceID: "personal", Queries: []string{"theme"}}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign recall: %v", err)
	}
	if _, err := s.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("source builder accepted belief kind: %v", err)
	}
	if _, err := s.ActiveBeliefGeneration(ctx, auth, "personal", model.GenerationVector); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("belief accessor accepted source kind: %v", err)
	}
}

func TestPublicRecallRerankSharesBindingAndPolicy(t *testing.T) {
	ctx := context.Background()
	deny := false
	em := fake.New()
	rr := &revokingReranker{Reranker: rrfake.New(), revoke: func() {}}
	p := model.SearchProfile{EmbeddingProfileID: em.Profile().ID, RerankerProfileID: rr.Profile().ID, CandidatePolicy: model.CandidatePolicyDenseRerankV1, DenseTopK: 50, MaxPairs: 50}
	s, a := evidenceService(t, minerva.WithReranker(rr, p), minerva.WithEmbedder(em), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return model.ErrDenied
		}
		return nil
	})))
	receipt, err := s.Remember(ctx, a, model.BeliefWrite{SpaceID: "personal", RequestID: "belief", Statement: "editor uses a dark theme", RecordKind: model.RecordPreference, Basis: model.BasisUnsupported, Status: model.StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.BuildBeliefIndex(ctx, a, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector}); err != nil {
		t.Fatal(err)
	}
	req := model.RecallRequest{SpaceID: "personal", Queries: []string{"dark theme"}, Strategy: model.StrategyDenseRerankV1}
	r, err := s.Recall(ctx, a, req)
	if err != nil || len(r.Items) != 1 || r.Items[0].Ref != receipt.Ref || r.Coverage.SearchProfileID != model.SearchProfileID(p) || r.Coverage.Rerank == nil || r.Coverage.Rerank.Validate() != nil {
		t.Fatalf("public rerank %+v %v", r, err)
	}
	rr.revoke = func() { deny = true }
	r, err = s.Recall(ctx, a, req)
	if err != nil || len(r.Items) != 0 || r.Status != "partial_index" || rr.calls != 2 || r.Coverage.Rerank.PostFiltered != 1 {
		t.Fatalf("late host denial %+v %v", r, err)
	}
}
