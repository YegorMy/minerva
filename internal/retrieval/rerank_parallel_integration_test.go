package retrieval_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

// gateStore turns the two candidate branches into explicit rendezvous points.
// No test below depends on elapsed time: each wait is a channel the other
// branch must close, so a sequential implementation deadlocks and the test
// context ends it.
type gateStore struct {
	*strategyStore
	lexStarted, lexRelease chan struct{}
	lexDone                atomic.Bool
	lexBlockedOnCtx        bool
	afterVector            func()
}

func (s *gateStore) QueryVectors(ctx context.Context, auth model.Auth, space, gen string, v []float32, k int) (model.QueryPage, error) {
	page, err := s.strategyStore.QueryVectors(ctx, auth, space, gen, v, k)
	if s.afterVector != nil {
		s.afterVector()
	}
	return page, err
}

func (s *gateStore) QueryLexical(ctx context.Context, auth model.Auth, space, gen, q string, k int) (model.QueryPage, error) {
	defer s.lexDone.Store(true)
	close(s.lexStarted)
	if s.lexBlockedOnCtx {
		<-ctx.Done()
		return model.QueryPage{}, ctx.Err()
	}
	select {
	case <-s.lexRelease:
	case <-ctx.Done():
		return model.QueryPage{}, ctx.Err()
	}
	return s.strategyStore.QueryLexical(ctx, auth, space, gen, q, k)
}

// gateEmbedder runs fn when the query vector is requested.
type gateEmbedder struct {
	*fake.Embedder
	onQuery func() error
}

func (g *gateEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if g.onQuery != nil {
		if err := g.onQuery(); err != nil {
			return nil, model.Usage{}, err
		}
	}
	return g.Embedder.Embed(ctx, kind, texts)
}

func parallelEngine(t *testing.T, st *gateStore, emb *gateEmbedder, h *harness) *retrieval.Engine {
	t.Helper()
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(st, h.service, emb, rr, rerankProfile(rr, model.StrategyRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newGate(h *harness) *gateStore {
	return &gateStore{strategyStore: &strategyStore{IndexStore: h.store}, lexStarted: make(chan struct{}), lexRelease: make(chan struct{})}
}

func TestRerankHybridOverlapsLexicalWithVectorBranch(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	h.build(t, model.GenerationLexical)
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyRerankV1, MaxItems: 100, MaxTokens: 65536}

	// Reference result: plain store, sequence unconstrained by gates.
	plain := &gateStore{strategyStore: &strategyStore{IndexStore: h.store}, lexStarted: make(chan struct{}), lexRelease: make(chan struct{})}
	close(plain.lexRelease)
	want, err := parallelEngine(t, plain, &gateEmbedder{Embedder: fake.New()}, h).Search(t.Context(), owner, req)
	if err != nil || want.Status != "matches" {
		t.Fatalf("reference %+v %v", want, err)
	}

	// lexicalFirst: lexical is already released and finishes while the query
	// embeds. Otherwise it stays blocked until the vector scan has returned.
	for _, lexicalFirst := range []bool{true, false} {
		st := newGate(h)
		emb := &gateEmbedder{Embedder: fake.New()}
		emb.onQuery = func() error {
			select {
			case <-st.lexStarted: // lexical began before the embedding returned
				return nil
			case <-t.Context().Done():
				return t.Context().Err()
			}
		}
		if lexicalFirst {
			close(st.lexRelease)
		} else {
			st.afterVector = func() { close(st.lexRelease) }
		}
		e := parallelEngine(t, st, emb, h)
		ctx, trace := ownertrace.StartSearch(t.Context())
		got, err := e.Search(ctx, owner, req)
		var logBuf bytes.Buffer
		trace.SearchDone(log.New(&logBuf, "", 0), "r", "ok")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("lexicalFirst=%v: result differs from reference: %v\n%+v\n%+v", lexicalFirst, err, got, want)
		}
		for _, f := range []string{"lexical_ms=", "lexical_wait_ms=", "query_embed_ms=", "dense_ms=", "filter_ms=", "total_ms="} {
			if !strings.Contains(logBuf.String(), f) {
				t.Fatalf("trace lacks %s: %s", f, logBuf.String())
			}
		}
	}
}

func TestRerankHybridVectorFailureStopsLexicalBeforeReturn(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	h.build(t, model.GenerationLexical)
	st := newGate(h)
	emb := &gateEmbedder{Embedder: fake.New(), onQuery: func() error {
		<-st.lexStarted
		return errors.New("embedder down")
	}}
	out, err := parallelEngine(t, st, emb, h).Search(t.Context(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyRerankV1})
	if err != nil || out.Status != "route_failed" || out.Coverage.Rerank.Detail != "candidate_route_failed" || len(out.Hits) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
	if !st.lexDone.Load() {
		t.Fatal("lexical branch outlived Search")
	}
}

func TestRerankHybridCancellationWaitsForLexicalBranch(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	h.build(t, model.GenerationLexical)
	st := newGate(h)
	st.lexBlockedOnCtx = true
	ctx, cancel := context.WithCancel(t.Context())
	emb := &gateEmbedder{Embedder: fake.New(), onQuery: func() error {
		<-st.lexStarted // both branches are live, then the caller cancels
		cancel()
		return nil
	}}
	_, err := parallelEngine(t, st, emb, h).Search(ctx, owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyRerankV1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if !st.lexDone.Load() {
		t.Fatal("lexical branch outlived Search")
	}
}

func TestRerankDenseOnlyNeverStartsLexical(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	st := newGate(h)
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(st, h.service, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Search(t.Context(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyDenseRerankV1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.lexStarted:
		t.Fatal("dense-only started lexical")
	default:
	}
}
