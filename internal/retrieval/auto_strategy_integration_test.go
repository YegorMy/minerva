package retrieval_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
)

type autoStore struct {
	*strategyStore
	activeError error
	pinnedReads int
	emptyVector bool
}

func (s *autoStore) ActiveGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error) {
	if kind == model.GenerationVector && s.activeError != nil {
		s.vectorResolves++
		return model.GenerationManifest{}, s.activeError
	}
	return s.strategyStore.ActiveGeneration(ctx, auth, space, kind)
}

func (s *autoStore) OpenGeneration(ctx context.Context, auth model.Auth, space, id string) (model.GenerationManifest, error) {
	s.pinnedReads++
	return s.IndexStore.OpenGeneration(ctx, auth, space, id)
}

func (s *autoStore) QueryVectors(ctx context.Context, auth model.Auth, space, gen string, v []float32, k int) (model.QueryPage, error) {
	if s.emptyVector {
		s.vectorQueries++
		return model.QueryPage{Exhausted: true}, nil
	}
	return s.strategyStore.QueryVectors(ctx, auth, space, gen, v, k)
}

type otherProfileEmbedder struct{ embed.Embedder }

func (e otherProfileEmbedder) Profile() model.EmbeddingProfile {
	p := e.Embedder.Profile()
	p.ModelRevision = "different-revision"
	p.ID = model.EmbeddingProfileID(p)
	return p
}

func TestAutoStrategyResolvesOnceWithoutFailureFallback(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		vector      bool
		pin         string
		embedder    embed.Embedder
		activeError error
		emptyVector bool
		want        model.SearchStrategy
		status      string
		wantError   error
	}{
		{name: "lexical-only", want: model.StrategyHybridRRFV1, status: "matches"},
		{name: "embedder-without-vector", embedder: fake.New(), want: model.StrategyHybridRRFV1, status: "matches"},
		{name: "active-vector", vector: true, embedder: fake.New(), want: model.StrategyDenseOnlyV1, status: "matches"},
		{name: "pinned-vector", vector: true, pin: "ready", embedder: fake.New(), want: model.StrategyDenseOnlyV1, status: "matches"},
		{name: "retired-pinned-vector", vector: true, pin: "retired", embedder: fake.New(), want: model.StrategyDenseOnlyV1, status: "matches"},
		{name: "missing-pin-without-active", pin: "missing", embedder: fake.New(), want: model.StrategyDenseOnlyV1, status: "route_unavailable"},
		{name: "missing-pin-with-active", vector: true, pin: "missing", embedder: fake.New(), want: model.StrategyDenseOnlyV1, status: "route_unavailable"},
		{name: "no-embedder", vector: true, want: model.StrategyDenseOnlyV1, status: "route_unavailable"},
		{name: "incompatible-embedder", vector: true, embedder: otherProfileEmbedder{fake.New()}, want: model.StrategyDenseOnlyV1, status: "route_unavailable"},
		{name: "provider-failure", vector: true, embedder: hookEmbedder{Embedder: fake.New(), failure: errors.New("PRIVATE_PROVIDER_INPUT")}, want: model.StrategyDenseOnlyV1, status: "route_failed"},
		{name: "active-read-failure", activeError: errors.New("storage unavailable"), want: model.StrategyDenseOnlyV1, status: "route_failed"},
		{name: "empty-vector-result", vector: true, embedder: fake.New(), emptyVector: true, want: model.StrategyDenseOnlyV1, status: "no_matches_in_searched_slice"},
		{name: "wrong-kind-pin", pin: "lexical", want: model.StrategyDenseOnlyV1, wantError: model.ErrInvalid},
		{name: "denied-active-read", activeError: model.ErrDenied, want: model.StrategyDenseOnlyV1, wantError: model.ErrDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			lex := h.build(t, model.GenerationLexical)
			var vec model.GenerationManifest
			if tc.vector {
				vec = h.build(t, model.GenerationVector)
			}
			req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"}
			switch tc.pin {
			case "ready", "retired":
				req.VectorGeneration = vec.ID
				if tc.pin == "retired" {
					h.importLinearEvents(t, 1, func(int) string { return "a new event for generation retirement" })
					if _, err := h.engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, ExpectedActive: vec.ID}); err != nil {
						t.Fatal(err)
					}
				}
			case "lexical":
				req.VectorGeneration = lex.ID
			case "missing":
				req.VectorGeneration = "missing-vector-generation"
			}
			var first model.SearchEvidenceResult
			for i, strategy := range []model.SearchStrategy{"", model.StrategyAutoV1, tc.want} {
				store := &autoStore{strategyStore: &strategyStore{IndexStore: h.store}, activeError: tc.activeError, emptyVector: tc.emptyVector}
				reader := &strategyReader{EvidenceReader: h.service}
				calls := 0
				var emb embed.Embedder
				if tc.embedder != nil {
					emb = hookEmbedder{Embedder: tc.embedder, hook: func() { calls++ }}
				}
				req.Strategy = strategy
				r, err := retrieval.New(store, reader, emb).Search(ctx, owner, req)
				if !errors.Is(err, tc.wantError) {
					t.Fatalf("strategy %q: %v", strategy, err)
				}
				if store.vectorResolves+store.pinnedReads != 1 || (tc.pin != "" && store.vectorResolves != 0) {
					t.Fatalf("generation resolved again or pin ignored: %+v %+v", store, store.strategyStore)
				}
				if tc.wantError != nil {
					if calls != 0 || store.lexicalResolves != 0 || store.lexicalQueries != 0 || store.vectorQueries != 0 || reader.exactCalls != 0 {
						t.Fatal("generation error reached retrieval or provider")
					}
					continue
				}
				if r.Coverage.Strategy != tc.want || !r.Coverage.Strategy.Concrete() || r.Status != tc.status || r.Coverage.Snapshot == "" {
					t.Fatalf("strategy %q: %+v", strategy, r)
				}
				if tc.want == model.StrategyDenseOnlyV1 {
					if reader.exactCalls != 0 || store.lexicalResolves != 0 || store.lexicalQueries != 0 {
						t.Fatal("auto fell back to lexical/exact")
					}
					for _, route := range r.Coverage.Routes[:2] {
						if route.Status != model.RouteStatusDisabled || route.Detail != model.RouteDetailNotSelected || route.GenerationID != "" {
							t.Fatal("disabled route misreported", route)
						}
					}
				} else if store.lexicalQueries != 1 || reader.exactCalls != 1 || calls != 0 {
					t.Fatal("lexical-only auto changed route selection")
				}
				if tc.status != "matches" && len(r.Hits) != 0 {
					t.Fatal("unavailable, failed or empty vector gained lexical hits")
				}
				if tc.pin == "ready" || tc.pin == "retired" {
					if r.Coverage.Routes[2].GenerationID != vec.ID {
						t.Fatal("pinned vector was replaced by active")
					}
				}
				if i == 0 {
					first = r
				} else if !reflect.DeepEqual(first, r) {
					t.Fatalf("alias changed output/coverage/snapshot: %q", strategy)
				}
			}
		})
	}
}

func TestAutoStrategyTracksNewActiveVectorPerRequest(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationLexical)
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyAutoV1}
	before, err := h.engine.Search(context.Background(), owner, req)
	if err != nil || before.Coverage.Strategy != model.StrategyHybridRRFV1 {
		t.Fatal(before, err)
	}
	h.build(t, model.GenerationVector)
	after, err := h.engine.Search(context.Background(), owner, req)
	if err != nil || after.Coverage.Strategy != model.StrategyDenseOnlyV1 || after.Coverage.Snapshot == before.Coverage.Snapshot {
		t.Fatal("auto did not follow vector publication", after, err)
	}
}
