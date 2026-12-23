package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/rerank"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

type probeReranker struct {
	rerank.Reranker
	docs   []string
	calls  int
	hook   func()
	scores func(int) []float64
	err    error
}

func (r *probeReranker) Rerank(ctx context.Context, q string, docs []string) ([]float64, model.RerankUsage, error) {
	r.calls++
	r.docs = append([]string(nil), docs...)
	if r.hook != nil {
		r.hook()
	}
	s, u, err := r.Reranker.Rerank(ctx, q, docs)
	if r.scores != nil {
		s = r.scores(len(docs))
	}
	if r.err != nil {
		err = r.err
	}
	return s, u, err
}

func rerankProfile(r rerank.Reranker, strategy model.SearchStrategy) model.SearchProfile {
	p := model.SearchProfile{EmbeddingProfileID: fake.New().Profile().ID, RerankerProfileID: r.Profile().ID, CandidatePolicy: string(strategy), DenseTopK: 50, MaxPairs: 50}
	if strategy == model.StrategyRerankV1 {
		p.LexicalTopK, p.MaxPairs = 50, 100
	}
	p.ID = model.SearchProfileID(p)
	return p
}

func TestRerankCanonicalPoolOrderingAndBudget(t *testing.T) {
	for _, strategy := range []model.SearchStrategy{model.StrategyRerankV1, model.StrategyDenseRerankV1} {
		t.Run(string(strategy), func(t *testing.T) {
			h := newHarness(t)
			h.build(t, model.GenerationVector)
			h.build(t, model.GenerationLexical)
			st := &strategyStore{IndexStore: h.store}
			reader := &strategyReader{EvidenceReader: h.service}
			r := &probeReranker{Reranker: rrfake.New(), scores: func(n int) []float64 {
				s := make([]float64, n)
				for i := range s {
					s[i] = float64(i) / float64(n)
				}
				return s
			}}
			var submitted []model.SpanRef
			p := rerankProfile(r, strategy)
			e, err := retrieval.NewWithReranker(st, reader, fake.New(), r, p, func(sp []model.SpanRef) { submitted = sp })
			if err != nil {
				t.Fatal(err)
			}
			req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: strategy, MaxItems: 100, MaxTokens: 65536}
			out, err := e.Search(context.Background(), owner, req)
			if err != nil || out.Status != "matches" || len(out.Hits) < 2 {
				t.Fatalf("%+v %v", out, err)
			}
			if out.Coverage.Rerank.Validate() != nil || out.Coverage.Rerank.Status != model.RerankOK || out.Coverage.SearchProfileID != p.ID || out.Coverage.Rerank.CandidatesSubmitted != len(submitted) {
				t.Fatalf("coverage %+v", out.Coverage)
			}
			if reader.exactCalls != 0 || st.vectorQueries != 1 || r.calls != 1 {
				t.Fatalf("route calls: %+v, exact=%d rr=%d", st, reader.exactCalls, r.calls)
			}
			if strategy == model.StrategyDenseRerankV1 && (st.lexicalQueries != 0 || st.lexicalResolves != 0) {
				t.Fatal("dense rerank ran lexical")
			}
			if strategy == model.StrategyRerankV1 && st.lexicalQueries != 1 {
				t.Fatal("union did not query lexical exactly once")
			}
			seen := map[string]bool{}
			for i, sp := range submitted {
				q, err := h.service.OpenSpan(context.Background(), owner, sp)
				if err != nil || q.Text != r.docs[i] {
					t.Fatal("noncanonical text sent", err)
				}
				b, _ := json.Marshal(sp)
				if seen[string(b)] {
					t.Fatal("duplicate span sent")
				}
				seen[string(b)] = true
				hit := out.Hits[len(out.Hits)-1-i]
				if hit.Score == nil || *hit.Score != float64(i)/float64(len(submitted)) || !reflect.DeepEqual(hit.Spans[0], sp) {
					t.Fatal("reranker score order lost")
				}
			}
			first, _ := json.Marshal(out.Hits[0])
			req.MaxTokens = len(first)
			limited, err := e.Search(context.Background(), owner, req)
			if err != nil || len(limited.Hits) != 1 || !reflect.DeepEqual(limited.Hits[0], out.Hits[0]) || limited.Limits.TokensEmitted != len(first) || !strings.Contains(limited.Coverage.TruncationReason, "tokens") {
				t.Fatalf("prefix budget: %+v %v", limited, err)
			}
			r.scores = func(n int) []float64 { return make([]float64, n) }
			req.MaxTokens = 65536
			tied, err := e.Search(context.Background(), owner, req)
			if err != nil {
				t.Fatal(err)
			}
			for i := range tied.Hits {
				if !reflect.DeepEqual(tied.Hits[i].Spans[0], submitted[i]) {
					t.Fatal("tie did not retain canonical key order")
				}
			}
		})
	}
}

func TestRerankLexicalQueryLimits(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	h.build(t, model.GenerationLexical)
	store := &strategyStore{IndexStore: h.store}
	emb := &reuseFake{Embedder: fake.New()}
	rr := &memoryReranker{Reranker: rrfake.New()}
	engine, err := retrieval.NewWithReranker(store, h.service, emb, rr, rerankProfile(rr, model.StrategyRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	projector, err := retrieval.NewProjector(retrieval.DefaultProjection())
	if err != nil {
		t.Fatal(err)
	}
	terms := make([]string, 65)
	for i := range terms {
		terms[i] = fmt.Sprintf("term%d", i)
	}
	first64 := strings.Join(terms[:64], " ")
	hexID := strings.Repeat("x", 2043) + "1" // normalizes to 4093 bytes plus a separator and "go"
	oversizedID := hexID + "xx"
	for _, tc := range []struct{ name, query, wantLexical string }{
		{"short repeated terms", "Machines machine Machines", "Machines machine Machines"},
		{"64 distinct", first64, first64},
		{"65 distinct", strings.Join(terms, " "), first64},
		{"early duplicate", "term0 " + first64, first64},
		{"65 repeats", strings.TrimSpace(strings.Repeat("memory ", 65)), "memory"},
		{"exactly 4096 normalized bytes", hexID + " go", hexID + " go"},
		{"over byte budget", hexID + " go a", hexID + " go"},
		{"skip oversized hex term", oversizedID + " memory", "memory"},
		{"only oversized hex term", oversizedID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := projector.Normalize(tc.wantLexical)
			if err != nil {
				t.Fatal(err)
			}
			store.lexicalQuery = ""
			emb.seen = nil
			rr.queries = nil
			req := model.SearchEvidenceRequest{SpaceID: "personal", Query: tc.query, Strategy: model.StrategyRerankV1}
			out, err := engine.Search(t.Context(), owner, req)
			if err != nil || out.Status != "matches" || len(out.Hits) == 0 || out.Coverage.Rerank.Status != model.RerankOK {
				t.Fatalf("status=%s, want matches, err=%v", out.Status, err)
			}
			if store.lexicalQuery != want {
				t.Fatalf("lexical query = %q, want %q", store.lexicalQuery, want)
			}
			if !reflect.DeepEqual(emb.seen, []string{tc.query}) || !reflect.DeepEqual(rr.queries, []string{tc.query}) {
				t.Fatal("embedder or reranker received a different query")
			}
		})
	}

	store.lexicalErr = errors.New("lexical index unavailable")
	rr.queries = nil
	out, err := engine.Search(t.Context(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: strings.Join(terms, " "), Strategy: model.StrategyRerankV1})
	if err != nil || out.Status != "route_failed" || out.Coverage.Rerank.Detail != "candidate_route_failed" || len(out.Hits) != 0 || len(rr.queries) != 0 {
		t.Fatalf("lexical failure: status=%s hits=%d calls=%d err=%v", out.Status, len(out.Hits), len(rr.queries), err)
	}
}

func TestRerankNoFallbackAndBadProviderResults(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	r := &probeReranker{Reranker: rrfake.New()}
	p := rerankProfile(r, model.StrategyRerankV1)
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), r, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyRerankV1}
	out, err := e.Search(context.Background(), owner, req)
	if err != nil || out.Status != "route_unavailable" || r.calls != 0 || len(out.Hits) != 0 {
		t.Fatalf("missing lexical: %+v %v", out, err)
	}
	h.build(t, model.GenerationLexical)
	for name, scores := range map[string]func(int) []float64{
		"count":       func(int) []float64 { return nil },
		"nan":         func(n int) []float64 { s := make([]float64, n); s[0] = math.NaN(); return s },
		"inf":         func(n int) []float64 { s := make([]float64, n); s[0] = math.Inf(1); return s },
		"probability": func(n int) []float64 { s := make([]float64, n); s[0] = 2; return s },
	} {
		t.Run(name, func(t *testing.T) {
			r.scores = scores
			out, err := e.Search(context.Background(), owner, req)
			if err != nil || out.Status != "route_failed" || len(out.Hits) != 0 || out.Coverage.Rerank.Validate() != nil {
				t.Fatalf("%+v %v", out, err)
			}
		})
	}
	r.scores = nil
	r.err = errors.New("PRIVATE_DOCUMENT_ERROR")
	out, err = e.Search(context.Background(), owner, req)
	b, _ := json.Marshal(out)
	if err != nil || out.Status != "route_failed" || strings.Contains(string(b), "PRIVATE_DOCUMENT_ERROR") {
		t.Fatalf("provider failure: %+v %v", out, err)
	}
	r.err = nil
	req.Strategy = model.StrategyDenseRerankV1
	before := r.calls
	out, err = e.Search(context.Background(), owner, req)
	if err != nil || out.Status != "route_unavailable" || r.calls != before {
		t.Fatal("candidate policy mismatch fell back")
	}
	req.Strategy = model.StrategyRerankV1
	out, err = h.engine.Search(context.Background(), owner, req)
	if err != nil || out.Status != "route_unavailable" || len(out.Hits) != 0 {
		t.Fatal("unconfigured reranker fell back")
	}
}

func TestRerankDenialRevisionAndDeletionBoundaries(t *testing.T) {
	for _, change := range []string{"deny-before", "revise-before", "delete-before", "deny-during", "revise-during", "delete-during"} {
		t.Run(change, func(t *testing.T) {
			deny := false
			h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
				if deny && r.Operation == policy.SourceRead {
					return model.ErrDenied
				}
				return nil
			}))
			h.build(t, model.GenerationVector)
			ref, err := h.service.LookupCurrent(context.Background(), owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
			if err != nil {
				t.Fatal(err)
			}
			event, err := h.service.OpenSource(context.Background(), owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
			if err != nil {
				t.Fatal(err)
			}
			mutate := func() {
				switch strings.Split(change, "-")[0] {
				case "deny":
					deny = true
				case "revise":
					h.importFixture(t, "revised")
				case "delete":
					if _, err := h.service.DeleteArtifact(context.Background(), owner, event.ArtifactID); err != nil {
						t.Fatal(err)
					}
				}
			}
			r := &probeReranker{Reranker: rrfake.New()}
			if strings.HasSuffix(change, "before") {
				mutate()
			} else {
				r.hook = mutate
			}
			e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), r, rerankProfile(r, model.StrategyDenseRerankV1), nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := e.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyDenseRerankV1})
			if err != nil || out.Coverage.Rerank.Validate() != nil {
				t.Fatalf("%+v %v", out, err)
			}
			for _, hit := range out.Hits {
				if hit.Spans[0].EventID == ref.EventID {
					t.Fatal("invalidated revision emitted")
				}
			}
			if change == "deny-before" && (r.calls != 0 || out.Coverage.Rerank.DroppedDenied == 0) {
				t.Fatal("denied candidate sent")
			}
			if strings.HasSuffix(change, "during") && (r.calls != 1 || out.Coverage.Rerank.PostFiltered == 0) {
				t.Fatalf("late change not filtered: %+v", out)
			}
			if change == "delete-before" && r.calls != 0 {
				t.Fatal("deleted candidate sent")
			}
		})
	}
}

func TestRerankCancellationRetainsUsage(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationVector)
	ctx, cancel := context.WithCancel(context.Background())
	r := &probeReranker{Reranker: rrfake.New(), hook: cancel}
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), r, rerankProfile(r, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyDenseRerankV1}
	out, err := e.Search(ctx, owner, req)
	if !errors.Is(err, context.Canceled) || len(out.Hits) != 0 || out.Coverage.Rerank.Usage.Calls == nil {
		t.Fatalf("cancel: %+v %v", out, err)
	}
	_, err = e.Search(ctx, owner, req)
	if !errors.Is(err, context.Canceled) || r.calls != 1 {
		t.Fatal("pre-cancel called adapter")
	}
}

type preparationChangeReader struct {
	retrieval.EvidenceReader
	afterSpan func()
}

type classificationErrorReader struct {
	preparationChangeReader
	changed *bool
}

func (r classificationErrorReader) OpenSource(ctx context.Context, auth model.Auth, ref model.SourceRef) (model.Event, error) {
	if *r.changed {
		return model.Event{}, errors.New("PRIVATE_TRANSIENT_READER_ERROR")
	}
	return r.EvidenceReader.OpenSource(ctx, auth, ref)
}

func (r preparationChangeReader) OpenSpan(ctx context.Context, auth model.Auth, span model.SpanRef) (model.SpanQuote, error) {
	q, err := r.EvidenceReader.OpenSpan(ctx, auth, span)
	if err == nil {
		r.afterSpan()
	}
	return q, err
}

func TestRerankPreparationWindowAndSmallCandidateCap(t *testing.T) {
	deny := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	}))
	h.build(t, model.GenerationVector)
	r := &probeReranker{Reranker: rrfake.New()}
	p := rerankProfile(r, model.StrategyDenseRerankV1)
	p.DenseTopK, p.MaxPairs, p.ID = 1, 1, ""
	p.ID = model.SearchProfileID(p)
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), r, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyDenseRerankV1}
	out, err := e.Search(context.Background(), owner, req)
	if err != nil || out.Status != "matches" || len(out.Hits) != 1 || out.Coverage.Rerank.CandidatesPooled != 1 || !strings.Contains(out.Coverage.TruncationReason, "vector_candidates") {
		t.Fatalf("bounded slice: %+v %v", out, err)
	}
	reader := preparationChangeReader{EvidenceReader: h.service, afterSpan: func() { deny = true }}
	e, err = retrieval.NewWithReranker(h.store, reader, fake.New(), r, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := r.calls
	out, err = e.Search(context.Background(), owner, req)
	if err != nil || out.Status != "no_matches_in_searched_slice" || !out.Coverage.Truncated || r.calls != before || len(out.Hits) != 0 || out.Coverage.Rerank.CandidatesSubmitted != 0 || out.Coverage.Rerank.DroppedDenied != 1 || out.Coverage.Rerank.Validate() != nil {
		t.Fatalf("prepared quote escaped policy gate: %+v %v", out, err)
	}
	deny = false
	transient := classificationErrorReader{preparationChangeReader: reader, changed: &deny}
	e, err = retrieval.NewWithReranker(h.store, transient, fake.New(), r, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err = e.Search(context.Background(), owner, req)
	if err != nil || out.Status != "route_failed" || out.Coverage.Rerank.Detail != "canonical_recheck_failed" || out.Coverage.Rerank.DroppedStale != 0 || out.Coverage.Rerank.DroppedDenied != 0 || len(out.Hits) != 0 || r.calls != before || out.Coverage.Rerank.Validate() != nil {
		t.Fatalf("transient failure became stale count: %+v %v", out, err)
	}
}
