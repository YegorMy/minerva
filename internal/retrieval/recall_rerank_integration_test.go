package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/rerank"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
	"github.com/YegorMy/minerva/storage"
)

type memoryReranker struct {
	rerank.Reranker
	queries   []string
	documents [][]string
	override  func(string, []string, []float64, model.RerankUsage) ([]float64, model.RerankUsage, error)
	changed   bool
}

func (r *memoryReranker) Profile() model.RerankerProfile {
	p := r.Reranker.Profile()
	if r.changed {
		p.ID = ""
		p.ModelRevision = "changed"
		p.ID = model.RerankerProfileID(p)
	}
	return p
}
func (r *memoryReranker) Rerank(ctx context.Context, q string, docs []string) ([]float64, model.RerankUsage, error) {
	r.queries = append(r.queries, q)
	r.documents = append(r.documents, append([]string(nil), docs...))
	s, u, err := r.Reranker.Rerank(ctx, q, docs)
	if r.override != nil {
		return r.override(q, docs, s, u)
	}
	return s, u, err
}

type memoryQueryStore struct {
	storage.IndexStore
	storage.BeliefIndexSource
	lexicalResolves, lexicalQueries, vectorQueries int
	vectorKs, lexicalKs                            []int
	afterQuery                                     func(*model.QueryPage)
	failureAt                                      int
}

func (s *memoryQueryStore) ActiveGeneration(ctx context.Context, a model.Auth, sp string, k model.GenerationKind) (model.GenerationManifest, error) {
	if k == model.GenerationBeliefLexical {
		s.lexicalResolves++
	}
	return s.IndexStore.ActiveGeneration(ctx, a, sp, k)
}
func (s *memoryQueryStore) QueryVectors(ctx context.Context, a model.Auth, sp, g string, v []float32, k int) (model.QueryPage, error) {
	s.vectorQueries++
	s.vectorKs = append(s.vectorKs, k)
	if s.failureAt == s.vectorQueries {
		return model.QueryPage{}, errors.New("PRIVATE query error")
	}
	p, err := s.IndexStore.QueryVectors(ctx, a, sp, g, v, k)
	if err == nil && s.afterQuery != nil {
		s.afterQuery(&p)
	}
	return p, err
}
func (s *memoryQueryStore) QueryLexical(ctx context.Context, a model.Auth, sp, g, q string, k int) (model.QueryPage, error) {
	s.lexicalQueries++
	s.lexicalKs = append(s.lexicalKs, k)
	p, err := s.IndexStore.QueryLexical(ctx, a, sp, g, q, k)
	if err == nil && s.afterQuery != nil {
		s.afterQuery(&p)
	}
	return p, err
}

func assertMemoryRerank(t *testing.T, out model.RecallResult, err error) {
	t.Helper()
	if err != nil || out.Coverage.Rerank == nil {
		t.Fatalf("recall %+v: %v", out, err)
	}
	if err := out.Coverage.Rerank.Validate(); err != nil {
		t.Fatalf("coverage %+v: %v", out.Coverage, err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "PRIVATE") {
		t.Fatal("private provider error escaped")
	}
}

func TestRecallRerankCanonicalPolicyOrderingAndBudget(t *testing.T) {
	for _, strategy := range []model.SearchStrategy{model.StrategyRerankV1, model.StrategyDenseRerankV1} {
		t.Run(string(strategy), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			big := rememberBelief(t, h, model.BeliefWrite{RequestID: "big", Statement: "Needle BIG " + strings.Repeat("b", 2000), Attribution: model.AttributionAssistant, Scope: model.Scope{Note: "scope retained"}})
			small := rememberBelief(t, h, model.BeliefWrite{RequestID: "small", Statement: "Needle SMALL"})
			rememberBelief(t, h, model.BeliefWrite{RequestID: "hidden-status", Statement: "Needle candidate", Status: model.StatusCandidate})
			rememberBelief(t, h, model.BeliefWrite{SpaceID: "work", RequestID: "foreign", Statement: "Needle foreign"})
			beliefBuild(t, h, model.GenerationBeliefVector)
			beliefBuild(t, h, model.GenerationBeliefLexical)
			rr := &memoryReranker{Reranker: rrfake.New(), override: func(_ string, docs []string, s []float64, u model.RerankUsage) ([]float64, model.RerankUsage, error) {
				for i, d := range docs {
					if strings.Contains(d, "BIG") {
						s[i] = 1
					} else {
						s[i] = 0
					}
				}
				return s, u, nil
			}}
			store := &memoryQueryStore{IndexStore: h.store, BeliefIndexSource: h.store}
			p := rerankProfile(rr, strategy)
			observerCalls := 0
			e, err := retrieval.NewWithReranker(store, h.service, fake.New(), rr, p, func([]model.SpanRef) { observerCalls++ })
			if err != nil {
				t.Fatal(err)
			}
			req := model.RecallRequest{SpaceID: "personal", Queries: []string{"Needle"}, Strategy: strategy, MaxTokens: 65536}
			out, err := e.Recall(ctx, owner, req)
			assertMemoryRerank(t, out, err)
			if out.Status != "matches" || len(out.Items) != 2 || out.Items[0].Ref != big || out.Items[1].Ref != small || out.Items[0].Scope.Note != "scope retained" || out.Items[0].Attribution != model.AttributionAssistant {
				t.Fatalf("ordering/metadata %+v", out)
			}
			rc := out.Coverage.Rerank
			if rc.CandidatesPooled != 3 || rc.CandidatesSubmitted != 2 || rc.DroppedStatus != 1 || len(rr.queries) != 1 || observerCalls != 0 || out.Coverage.SearchProfileID != p.ID {
				t.Fatalf("pool %+v", out)
			}
			for _, d := range rr.documents[0] {
				if !strings.HasPrefix(d, "Needle ") || strings.Contains(d, "candidate") || strings.Contains(d, "foreign") {
					t.Fatal("noncanonical/subset text sent")
				}
			}
			if strategy == model.StrategyDenseRerankV1 && (store.lexicalResolves != 0 || store.lexicalQueries != 0) {
				t.Fatal("dense-only consulted lexical")
			}
			if strategy == model.StrategyRerankV1 && store.lexicalQueries != 1 {
				t.Fatal("union skipped lexical")
			}
			sb, _ := json.Marshal(out.Items[1])
			req.MaxTokens = len(sb)
			out, err = e.Recall(ctx, owner, req)
			assertMemoryRerank(t, out, err)
			if len(out.Items) != 1 || out.Items[0].Ref != small || out.Limits.TokensEmitted != len(sb) || !strings.Contains(out.Coverage.TruncationReason, "tokens") || out.Coverage.Rerank.PostFiltered != 0 {
				t.Fatalf("large first starved smaller hit: %+v", out)
			}
			req.MaxTokens = 1
			out, err = e.Recall(ctx, owner, req)
			assertMemoryRerank(t, out, err)
			if out.Status != "budget_exhausted" || len(out.Items) != 0 {
				t.Fatalf("real budget exhaustion %+v", out)
			}
			rr.override = nil
			req.MaxTokens = 65536
			out, err = e.Recall(ctx, owner, req)
			assertMemoryRerank(t, out, err)
			key := func(r model.MemoryRef) string { b, _ := json.Marshal(r); return string(b) }
			if key(out.Items[0].Ref) > key(out.Items[1].Ref) {
				t.Fatal("ties not by MemoryRef")
			}
			before := len(rr.queries)
			req.Strategy = model.StrategyAutoV1
			out, err = e.Recall(ctx, owner, req)
			if err != nil || out.Coverage.Strategy != model.StrategyDenseOnlyV1 || out.Coverage.Rerank != nil || len(rr.queries) != before {
				t.Fatal("auto selected rerank", err)
			}
		})
	}
}

func TestRecallRerankMultiQueryFusionAndUsage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, name := range []string{"A", "B", "C"} {
		rememberBelief(t, h, model.BeliefWrite{RequestID: name, Statement: name})
	}
	beliefBuild(t, h, model.GenerationBeliefVector)
	rr := &memoryReranker{Reranker: rrfake.New(), override: func(q string, docs []string, s []float64, u model.RerankUsage) ([]float64, model.RerankUsage, error) {
		for i, d := range docs {
			if q == "alpha" {
				s[i] = map[string]float64{"A": .9, "B": .8, "C": .7}[d]
			} else {
				s[i] = map[string]float64{"A": .01, "B": .02, "C": .03}[d]
			}
		}
		if q == "beta" {
			u.TotalTokens = nil
		}
		return s, u, nil
	}}
	p := rerankProfile(rr, model.StrategyDenseRerankV1)
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), rr, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := model.RecallRequest{SpaceID: "personal", Queries: []string{" beta ", "alpha", "beta"}, Strategy: model.StrategyDenseRerankV1}
	out, err := e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	rc := out.Coverage.Rerank
	if len(out.Items) != 3 || out.Items[2].Text != "B" || !reflect.DeepEqual(rr.queries, []string{"alpha", "beta"}) {
		t.Fatalf("raw scores mixed or duplicate calls: %+v %v", out, rr.queries)
	}
	if rc.PoolCap != 2*p.MaxPairs || rc.CandidatesPooled != 6 || rc.CandidatesSubmitted != 6 || rc.Usage.Calls == nil || *rc.Usage.Calls != 2 || rc.Usage.TotalTokens != nil || rc.Usage.InputTokens != nil {
		t.Fatalf("pair/usage aggregation %+v", rc)
	}
	firstSnapshot := out.Coverage.Snapshot
	req.Queries = []string{"alpha", "beta"}
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Coverage.Snapshot != firstSnapshot {
		t.Fatal("query normalization changed snapshot")
	}
	req.MaxItems = 1
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if len(out.Items) != 1 || out.Limits.ItemsEmitted != 1 || !strings.Contains(out.Coverage.TruncationReason, "items") || out.Coverage.Snapshot == firstSnapshot {
		t.Fatalf("shared budget/identity %+v", out)
	}
	p.ID = ""
	p.DenseTopK = 40
	p.ID = model.SearchProfileID(p)
	e2, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), rr, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.MaxItems = 0
	out, err = e2.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Coverage.Snapshot == firstSnapshot {
		t.Fatal("search profile absent from snapshot")
	}
}

func TestRecallRerankFailureIsAtomicAcrossQueries(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha beta"})
	beliefBuild(t, h, model.GenerationBeliefVector)
	for _, failure := range []string{"count", "nan", "infinity", "probability", "provider", "usage", "binding", "route", "oversized"} {
		t.Run(failure, func(t *testing.T) {
			rr := &memoryReranker{Reranker: rrfake.New()}
			rr.override = func(q string, _ []string, s []float64, u model.RerankUsage) ([]float64, model.RerankUsage, error) {
				if q != "beta" {
					return s, u, nil
				}
				switch failure {
				case "count":
					s = nil
				case "nan":
					s[0] = math.NaN()
				case "infinity":
					s[0] = math.Inf(1)
				case "probability":
					s[0] = 2
				case "provider", "oversized":
					return nil, u, errors.New("PRIVATE oversized/provider error")
				case "usage":
					n := int64(-1)
					u.Calls = &n
				case "binding":
					rr.changed = true
				}
				return s, u, nil
			}
			store := &memoryQueryStore{IndexStore: h.store, BeliefIndexSource: h.store}
			if failure == "route" {
				store.failureAt = 2
			}
			e, err := retrieval.NewWithReranker(store, h.service, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha", "beta"}, Strategy: model.StrategyDenseRerankV1})
			assertMemoryRerank(t, out, err)
			if out.Status != "route_failed" || len(out.Items) != 0 || out.Limits.TokensEmitted != 0 {
				t.Fatalf("partial query fallback %+v", out)
			}
			if failure == "route" && (len(rr.queries) != 1 || *out.Coverage.Rerank.Usage.Calls != 1) {
				t.Fatal("prior call usage lost")
			}
		})
	}
}

func TestRecallRerankUnavailableAndCaps(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, s := range []string{"alpha first", "alpha second", "alpha third"} {
		rememberBelief(t, h, model.BeliefWrite{RequestID: s, Statement: s})
	}
	beliefBuild(t, h, model.GenerationBeliefVector)
	req := model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyRerankV1}
	out, err := h.engine.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Status != "route_unavailable" || len(out.Items) != 0 {
		t.Fatal("missing reranker fallback")
	}
	rr := &memoryReranker{Reranker: rrfake.New()}
	p := rerankProfile(rr, model.StrategyRerankV1)
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), rr, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Status != "route_unavailable" || len(rr.queries) != 0 {
		t.Fatal("missing lexical fallback")
	}
	beliefBuild(t, h, model.GenerationBeliefLexical)
	req.Strategy = model.StrategyDenseRerankV1
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Status != "route_unavailable" || len(rr.queries) != 0 {
		t.Fatal("wrong policy fallback")
	}
	p = rerankProfile(rr, model.StrategyDenseRerankV1)
	p.ID = ""
	p.DenseTopK = 1
	p.MaxPairs = 1
	p.ID = model.SearchProfileID(p)
	store := &memoryQueryStore{IndexStore: h.store, BeliefIndexSource: h.store}
	e, err = retrieval.NewWithReranker(store, h.service, fake.New(), rr, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if len(out.Items) != 1 || out.Coverage.Rerank.CandidatesPooled != 1 || !strings.Contains(out.Coverage.TruncationReason, "vector_candidates") || !reflect.DeepEqual(store.vectorKs, []int{1}) {
		t.Fatalf("cap ignored %+v", out)
	}
	req.VectorGeneration = "missing"
	out, err = e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Status != "route_unavailable" || len(rr.queries) != 1 {
		t.Fatal("missing pinned generation fell back")
	}
}

func TestRecallRerankProtectionAndMovingSnapshot(t *testing.T) {
	for _, change := range []string{"deny-root-before", "deny-memory-before", "revise-before", "delete-before", "deny-root-during", "deny-memory-during", "revise-during", "delete-during", "unrelated-during"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			denyRoot, denyMemory := false, false
			h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
				if denyRoot && r.Operation == policy.SourceRead || denyMemory && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
					return errors.New("PRIVATE denied")
				}
				return nil
			}))
			src, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
			if err != nil {
				t.Fatal(err)
			}
			event, err := h.service.OpenSource(ctx, owner, model.SourceRef{EventID: src.EventID, Revision: src.Revision})
			if err != nil {
				t.Fatal(err)
			}
			ref := rememberBelief(t, h, model.BeliefWrite{RequestID: "root", Statement: "alpha derived", Basis: model.BasisReported, Evidence: []model.EvidenceRef{{Event: &model.SourceRef{EventID: src.EventID, Revision: src.Revision}}}})
			beliefBuild(t, h, model.GenerationBeliefVector)
			once := false
			mutate := func() {
				if once {
					return
				}
				once = true
				switch {
				case strings.HasPrefix(change, "deny-root"):
					denyRoot = true
				case strings.HasPrefix(change, "deny-memory"):
					denyMemory = true
				case strings.HasPrefix(change, "revise"):
					rememberBelief(t, h, model.BeliefWrite{ID: ref.ID, ExpectedRevision: 1, RequestID: "new-rev", Statement: "replacement"})
				case strings.HasPrefix(change, "delete"):
					if _, err := h.service.DeleteArtifact(ctx, owner, event.ArtifactID); err != nil {
						t.Fatal(err)
					}
				case strings.HasPrefix(change, "unrelated"):
					rememberBelief(t, h, model.BeliefWrite{RequestID: "unrelated", Statement: "unrelated"})
				}
			}
			rr := &memoryReranker{Reranker: rrfake.New()}
			var reader retrieval.EvidenceReader = h.service
			if strings.HasSuffix(change, "before") {
				reader = beliefHookReader{Service: h.service, after: mutate}
			} else {
				rr.override = func(_ string, _ []string, s []float64, u model.RerankUsage) ([]float64, model.RerankUsage, error) {
					mutate()
					return s, u, nil
				}
			}
			e, err := retrieval.NewWithReranker(h.store, reader, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyDenseRerankV1})
			assertMemoryRerank(t, out, err)
			if len(out.Items) != 0 || out.Status != "partial_index" {
				t.Fatalf("late protection/freshness leak %+v", out)
			}
			if strings.HasSuffix(change, "before") && (len(rr.queries) != 0 || out.Coverage.Rerank.CandidatesSubmitted != 0) {
				t.Fatal("prepared forbidden text sent")
			}
			if strings.HasSuffix(change, "during") && (len(rr.queries) != 1 || out.Coverage.Rerank.PostFiltered != 1) {
				t.Fatalf("post-call invalidation uncounted %+v", out)
			}
		})
	}
}

func TestRecallRerankEmptyStatusAndCancellation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha", Status: model.StatusCandidate})
	beliefBuild(t, h, model.GenerationBeliefVector)
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyDenseRerankV1}
	out, err := e.Recall(ctx, owner, req)
	assertMemoryRerank(t, out, err)
	if out.Status != "no_matches_in_searched_slice" || out.Coverage.Rerank.DroppedStatus != 1 || len(rr.queries) != 0 || *out.Coverage.Rerank.Usage.Calls != 0 {
		t.Fatalf("empty allowed subset %+v", out)
	}
	req.Statuses = []string{model.StatusCandidate}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rr.override = func(_ string, _ []string, s []float64, u model.RerankUsage) ([]float64, model.RerankUsage, error) {
		cancel()
		return s, u, nil
	}
	out, err = e.Recall(cancelCtx, owner, req)
	if !errors.Is(err, context.Canceled) || len(out.Items) != 0 || out.Coverage.Rerank == nil || out.Coverage.Rerank.Status != model.RerankFailed || out.Coverage.Rerank.Usage.Calls == nil || *out.Coverage.Rerank.Usage.Calls != 1 || out.Coverage.Rerank.Validate() != nil {
		t.Fatalf("cancel loses usage %+v %v", out, err)
	}
	_, err = e.Recall(cancelCtx, owner, req)
	if !errors.Is(err, context.Canceled) || len(rr.queries) != 1 {
		t.Fatal("pre-cancel reached provider")
	}
}

func TestRecallPlainSkipsOversizedItem(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	big := rememberBelief(t, h, model.BeliefWrite{RequestID: "big", Statement: "alpha " + strings.Repeat("a", 2000)})
	small := rememberBelief(t, h, model.BeliefWrite{RequestID: "small", Statement: "alpha small"})
	beliefBuild(t, h, model.GenerationBeliefVector)
	store := &memoryQueryStore{IndexStore: h.store, BeliefIndexSource: h.store, afterQuery: func(p *model.QueryPage) {
		sort.Slice(p.Hits, func(i, j int) bool { return *p.Hits[i].Memory == big && *p.Hits[j].Memory != big })
		for i := range p.Hits {
			p.Hits[i].Rank = i + 1
		}
	}}
	e := retrieval.New(store, h.service, fake.New())
	req := model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, MaxTokens: 65536}
	out, err := e.Recall(ctx, owner, req)
	if err != nil || len(out.Items) != 2 || out.Items[0].Ref != big {
		t.Fatalf("setup %+v %v", out, err)
	}
	b, _ := json.Marshal(out.Items[1])
	req.MaxTokens = len(b)
	out, err = e.Recall(ctx, owner, req)
	if err != nil || len(out.Items) != 1 || out.Items[0].Ref != small || out.Limits.TokensEmitted != len(b) || !strings.Contains(out.Coverage.TruncationReason, "tokens") {
		t.Fatalf("plain oversized %+v %v", out, err)
	}
}

func TestRecallRerankRejectsMalformedPoolAndOversizedPair(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha " + strings.Repeat("b", 8184)})
	beliefBuild(t, h, model.GenerationBeliefVector)
	for _, mode := range []string{"missing-target", "source-spans", "wrong-kind", "rank", "oversized-pair"} {
		t.Run(mode, func(t *testing.T) {
			store := &memoryQueryStore{IndexStore: h.store, BeliefIndexSource: h.store, afterQuery: func(p *model.QueryPage) {
				switch mode {
				case "missing-target":
					p.Hits[0].Memory = nil
				case "source-spans":
					p.Hits[0].Spans = []model.SpanRef{{}}
				case "wrong-kind":
					p.Hits[0].Memory.Kind = model.RefCorrection
				case "rank":
					p.Hits[0].Rank = 0
				}
			}}
			rr := &memoryReranker{Reranker: rrfake.New()}
			e, err := retrieval.NewWithReranker(store, h.service, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyDenseRerankV1})
			assertMemoryRerank(t, out, err)
			if out.Status != "route_failed" || len(out.Items) != 0 {
				t.Fatalf("bad candidate/pair returned %+v", out)
			}
			wantCalls := 0
			if mode == "oversized-pair" {
				wantCalls = 1
			}
			if len(rr.queries) != wantCalls {
				t.Fatal("bad pool sent to provider")
			}
		})
	}
}

func TestRecallRerankClosesFinalPreparationWindow(t *testing.T) {
	deny := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return model.ErrDenied
		}
		return nil
	}))
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha"})
	beliefBuild(t, h, model.GenerationBeliefVector)
	reads := 0
	reader := beliefHookReader{Service: h.service, after: func() {
		reads++
		if reads == 2 {
			deny = true
		}
	}}
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(h.store, reader, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Recall(context.Background(), owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyDenseRerankV1})
	assertMemoryRerank(t, out, err)
	if len(out.Items) != 0 || out.Status != "partial_index" || len(rr.queries) != 1 || out.Coverage.Rerank.PostFiltered != 1 {
		t.Fatalf("prepared output escaped policy check %+v", out)
	}
}
