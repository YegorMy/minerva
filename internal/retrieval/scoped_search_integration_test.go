package retrieval_test

import (
	"context"
	"errors"
	"testing"

	"aluna/minerva/embed/fake"
	"aluna/minerva/internal/retrieval"
	"aluna/minerva/model"
)

func TestScopedEvidenceDenseRoutingAndCanonicalQuotes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ref, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	source := model.SourceRef{EventID: ref.EventID, Revision: ref.Revision}
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "обсуждение памяти", Scope: &model.SourceScope{Source: &source}}
	store := &strategyStore{IndexStore: h.store}
	reader := &strategyReader{EvidenceReader: h.service}
	engine := retrieval.New(store, reader, fake.New())
	// Even without a vector generation scoped auto cannot run global exact/FTS.
	r, err := engine.Search(ctx, owner, req)
	if err != nil || len(r.Hits) != 0 || r.Coverage.Strategy != model.StrategyDenseOnlyV1 || reader.exactCalls != 0 || store.lexicalQueries != 0 {
		t.Fatalf("missing vectors retried a different route: %+v %v", r, err)
	}
	h.build(t, model.GenerationVector)
	r, err = engine.Search(ctx, owner, req)
	if err != nil || len(r.Hits) == 0 || r.Coverage.Strategy != model.StrategyDenseOnlyV1 || store.vectorQueries != 0 || reader.exactCalls != 0 {
		t.Fatalf("scoped dense routing %+v %v", r, err)
	}
	for _, hit := range r.Hits {
		for _, sp := range hit.Spans {
			q, err := h.service.OpenSpan(ctx, owner, sp)
			if err != nil || q.Text == "" {
				t.Fatal("scoped hit lost canonical quote", err)
			}
		}
	}
	for _, strategy := range []model.SearchStrategy{model.StrategyHybridRRFV1, model.StrategyDenseIdentifierPriorityV1, model.StrategyRerankV1, model.StrategyDenseRerankV1} {
		req.Strategy = strategy
		if _, err := engine.Search(ctx, owner, req); !errors.Is(err, model.ErrInvalid) {
			t.Fatal("scope accepted an unscoped route", strategy, err)
		}
	}
}
