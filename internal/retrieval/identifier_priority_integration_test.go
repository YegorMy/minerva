package retrieval_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// Fixed test vectors make the identifier source rank below the ordinary dense
// prefix. These vectors test ranking contracts, never semantic quality.
type priorityEmbedder struct{}

func (priorityEmbedder) Profile() model.EmbeddingProfile {
	p := fake.New().Profile()
	p.Provider, p.Dimensions = "identifier-contract-test", 2
	p.ID = model.EmbeddingProfileID(p)
	return p
}

func (priorityEmbedder) Embed(_ context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	var vectors [][]float32
	for _, text := range texts {
		v := []float32{1, 0}
		if kind == embed.KindDocument && strings.HasPrefix(text, "needle ") {
			v = []float32{0, 1}
		}
		vectors = append(vectors, v)
	}
	return vectors, model.Usage{}, nil
}

type countingSpanReader struct {
	retrieval.EvidenceReader
	proofs int
}

func (r *countingSpanReader) OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error) {
	r.proofs++
	return r.EvidenceReader.OpenSpan(ctx, auth, ref)
}

func TestIdentifierPriorityPromotesOnlyVerifiedSpanAndNoMatchKeepsDense(t *testing.T) {
	denied := ""
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if denied != "" && req.Operation == policy.SourceRead && req.ObjectID == denied {
			return errors.New("denied")
		}
		return nil
	}))
	h.importLinearEvents(t, 8, func(i int) string {
		if i == 7 {
			return "needle API_7 USER_8 confirmed"
		}
		return "ordinary source entry"
	})
	h.engine = retrieval.New(h.store, h.service, priorityEmbedder{})
	h.build(t, model.GenerationLexical)
	h.build(t, model.GenerationVector)
	reader := &countingSpanReader{EvidenceReader: h.service}
	store := &strategyStore{IndexStore: h.store}
	engine := retrieval.New(store, reader, priorityEmbedder{})
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "retrieve API_7 USER_8", MaxItems: 5, Strategy: model.StrategyDenseOnlyV1}
	dense, err := engine.Search(context.Background(), owner, req)
	if err != nil || len(dense.Hits) != 5 {
		t.Fatal(dense, err)
	}
	req.Strategy = model.StrategyDenseIdentifierPriorityV1
	got, err := engine.Search(context.Background(), owner, req)
	if err != nil || len(got.Hits) != 5 || reader.proofs != 1 || !slices.Contains(got.Hits[0].Routes, "lexical") {
		t.Fatalf("priority did not run once: %+v %v proofs=%d", got, err, reader.proofs)
	}
	q, err := h.service.OpenSpan(context.Background(), owner, got.Hits[0].Spans[0])
	if err != nil || !strings.HasPrefix(q.Text, "needle ") {
		t.Fatal("wrong priority source", err)
	}
	for i := 1; i < len(got.Hits); i++ {
		if !reflect.DeepEqual(got.Hits[i].Spans, dense.Hits[i-1].Spans) || !slices.Equal(got.Hits[i].Routes, []string{"vector"}) {
			t.Fatal("lexical tail displaced more than one dense slot")
		}
	}
	denied = got.Hits[0].Spans[0].EventID
	got, err = engine.Search(context.Background(), owner, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range got.Hits {
		if hit.Spans[0].EventID == denied || slices.Contains(hit.Routes, "lexical") {
			t.Fatal("denied identifier source was promoted")
		}
	}
	denied = ""
	for _, query := range []string{"retrieve ordinary sources", "MISSING_404", "API_7 MISSING_404"} {
		req.Query, req.Strategy = query, model.StrategyDenseOnlyV1
		dense, err = engine.Search(context.Background(), owner, req)
		if err != nil {
			t.Fatal(err)
		}
		before := store.lexicalQueries
		req.Strategy = model.StrategyDenseIdentifierPriorityV1
		got, err = engine.Search(context.Background(), owner, req)
		if err != nil || !reflect.DeepEqual(got.Hits, dense.Hits) {
			t.Fatal("no qualified priority changed dense results", query, err)
		}
		if query == "retrieve ordinary sources" && store.lexicalQueries != before {
			t.Fatal("query without identifiers executed lexical retrieval")
		}
	}
}

func TestIdentifierCandidateLimitIsReportedAndVectorFailureHasNoFallback(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 30, func(int) string { return "year 2024 ordinary source" })
	h.build(t, model.GenerationLexical)
	h.build(t, model.GenerationVector)
	reader := &countingSpanReader{EvidenceReader: h.service}
	engine := retrieval.New(h.store, reader, fake.New())
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "2024", Strategy: model.StrategyDenseIdentifierPriorityV1, MaxItems: 5}
	r, err := engine.Search(context.Background(), owner, req)
	if err != nil || reader.proofs != 20 || !strings.Contains(r.Coverage.TruncationReason, "identifier_candidates") || r.Coverage.Routes[1].Status != "partial" {
		t.Fatalf("candidate cap not enforced/reported: %+v err=%v proofs=%d", r, err, reader.proofs)
	}
	for _, emb := range []embed.Embedder{nil, hookEmbedder{Embedder: fake.New(), failure: errors.New("PRIVATE_PROVIDER_INPUT")}} {
		reader.proofs = 0
		engine = retrieval.New(h.store, reader, emb)
		r, err = engine.Search(context.Background(), owner, req)
		if err != nil || len(r.Hits) != 0 || (r.Status != "route_failed" && r.Status != "route_unavailable") || reader.proofs != 0 {
			t.Fatal("identifier lookup masked unavailable vector", r, err)
		}
	}
}
