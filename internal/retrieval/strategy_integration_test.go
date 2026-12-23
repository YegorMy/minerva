package retrieval_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

type strategyStore struct {
	storage.IndexStore
	lexicalResolves, lexicalQueries, vectorResolves, vectorQueries int
	lexicalErr                                                     error
	lexicalQuery                                                   string
}

func (s *strategyStore) ActiveGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error) {
	if kind == model.GenerationLexical {
		s.lexicalResolves++
	} else if kind == model.GenerationVector {
		s.vectorResolves++
	}
	return s.IndexStore.ActiveGeneration(ctx, auth, space, kind)
}

func (s *strategyStore) QueryLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int) (model.QueryPage, error) {
	s.lexicalQueries++
	s.lexicalQuery = query
	if s.lexicalErr != nil {
		return model.QueryPage{}, s.lexicalErr
	}
	return s.IndexStore.QueryLexical(ctx, auth, space, gen, query, k)
}

func (s *strategyStore) QueryVectors(ctx context.Context, auth model.Auth, space, gen string, v []float32, k int) (model.QueryPage, error) {
	s.vectorQueries++
	return s.IndexStore.QueryVectors(ctx, auth, space, gen, v, k)
}

type strategyReader struct {
	retrieval.EvidenceReader
	exactCalls int
}

func (r *strategyReader) SearchSources(ctx context.Context, auth model.Auth, q model.SearchQuery) (model.SearchPage, error) {
	r.exactCalls++
	return r.EvidenceReader.SearchSources(ctx, auth, q)
}

func TestDenseStrategyUsesOnlyVectorRankAndPreservesOutputGates(t *testing.T) {
	ctx := context.Background()
	deniedID := ""
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deniedID != "" && r.Operation == policy.SourceRead && r.ObjectID == deniedID {
			return errors.New("host denial")
		}
		return nil
	}))
	h.build(t, model.GenerationLexical)
	gen := h.build(t, model.GenerationVector)
	store := &strategyStore{IndexStore: h.store}
	reader := &strategyReader{EvidenceReader: h.service}
	calls := 0
	engine := retrieval.New(store, reader, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", MaxItems: 5, Strategy: model.StrategyDenseOnlyV1, VectorGeneration: gen.ID}
	r, err := engine.Search(ctx, owner, req)
	if err != nil || len(r.Hits) == 0 || r.Coverage.Strategy != req.Strategy {
		t.Fatalf("dense search: %+v %v", r, err)
	}
	if reader.exactCalls != 0 || store.lexicalResolves != 0 || store.lexicalQueries != 0 || store.vectorQueries != 1 || calls != 1 {
		t.Fatalf("unselected route ran: reader=%+v store=%+v embed=%d", reader, store, calls)
	}
	for _, route := range r.Coverage.Routes {
		if route.Name != "vector" && (route.Status != model.RouteStatusDisabled || route.Detail != model.RouteDetailNotSelected || route.GenerationID != "" || route.ProfileID != "") {
			t.Fatalf("disabled route misreported: %+v", route)
		}
	}
	v, _, err := fake.New().Embed(ctx, embed.KindQuery, []string{req.Query})
	if err != nil {
		t.Fatal(err)
	}
	page, err := h.store.QueryVectors(ctx, owner, "personal", gen.ID, v[0], 512)
	if err != nil || len(r.Hits) != min(5, len(page.Hits)) {
		t.Fatal("dense route lost candidates", err)
	}
	for i, hit := range r.Hits {
		if !reflect.DeepEqual(hit.Spans, page.Hits[i].Spans) || !slices.Equal(hit.Routes, []string{"vector"}) || hit.Rank != i+1 {
			t.Fatalf("vector rank/provenance changed: %+v vs %+v", hit, page.Hits[i])
		}
	}
	// A disabled generation is neither resolved nor validated.
	req.LexicalGeneration = "not-a-generation"
	ignored, err := engine.Search(ctx, owner, req)
	if err != nil || !reflect.DeepEqual(ignored.Hits, r.Hits) || ignored.Coverage.Snapshot != r.Coverage.Snapshot {
		t.Fatal("disabled generation affected search", err)
	}
	deniedID = r.Hits[0].Spans[0].EventID
	filtered, err := engine.Search(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range filtered.Hits {
		if hit.Spans[0].EventID == deniedID {
			t.Fatal("dense-only bypassed current host policy")
		}
	}
	deniedID = ""
	req.MaxTokens = 1
	limited, err := engine.Search(ctx, owner, req)
	if err != nil || limited.Status != "budget_exhausted" || len(limited.Hits) != 0 || !limited.Coverage.Truncated {
		t.Fatal("dense-only bypassed byte budget", limited, err)
	}
	if reader.exactCalls != 0 || store.lexicalResolves != 0 || store.lexicalQueries != 0 {
		t.Fatal("disabled route ran during filtering/budget handling")
	}
}

func TestStrategyValidationDefaultSnapshotAndNoFallback(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	ctx := context.Background()
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"}
	defaultResult, err := h.engine.Search(ctx, owner, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Strategy = model.StrategyDenseOnlyV1
	explicit, err := h.engine.Search(ctx, owner, req)
	if err != nil || !reflect.DeepEqual(defaultResult, explicit) {
		t.Fatal("empty strategy did not select dense with active vector", err)
	}
	req.Strategy = model.StrategyHybridRRFV1
	hybrid, err := h.engine.Search(ctx, owner, req)
	if err != nil || hybrid.Coverage.Snapshot == defaultResult.Coverage.Snapshot {
		t.Fatal("strategy missing from snapshot", err)
	}
	// Both snapshots above have the same generation IDs (no lexical index).
	// Now ensure usable lexical evidence still cannot mask dense route failure.
	h.build(t, model.GenerationLexical)
	req.Strategy = model.StrategyDenseOnlyV1
	for name, emb := range map[string]embed.Embedder{
		"failed":      hookEmbedder{Embedder: fake.New(), failure: errors.New("PRIVATE_PROVIDER_INPUT")},
		"unavailable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			engine := retrieval.New(h.store, h.service, emb)
			r, err := engine.Search(ctx, owner, req)
			if err != nil || len(r.Hits) != 0 || r.Status != "route_"+name || r.Coverage.Routes[2].Status != name {
				t.Fatalf("dense failure became fallback or absence: %+v %v", r, err)
			}
		})
	}
	store := &strategyStore{IndexStore: h.store}
	reader := &strategyReader{EvidenceReader: h.service}
	calls := 0
	engine := retrieval.New(store, reader, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	req.Strategy = "unknown"
	if _, err := engine.Search(ctx, owner, req); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("unknown strategy accepted", err)
	}
	req.Strategy = model.StrategyDenseOnlyV1
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := engine.Search(cancelled, owner, req); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled search accepted", err)
	}
	if calls != 0 || reader.exactCalls != 0 || store.lexicalResolves != 0 || store.lexicalQueries != 0 || store.vectorResolves != 0 || store.vectorQueries != 0 {
		t.Fatal("invalid/cancelled strategy made route/provider calls")
	}
}
