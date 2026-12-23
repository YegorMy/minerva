package retrieval_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	rrfake "github.com/YegorMy/minerva/rerank/fake"
)

// These cases change only the host gate: finishRecall's moving-watermark
// invalidation must not mask an incorrect per-ref/per-query postDrop count.
func assertAccountingWatermarks(t *testing.T, h *harness, memory, control int64, out model.RecallResult) {
	t.Helper()
	m, c, err := h.store.MemoryWatermarks(context.Background(), owner, "personal")
	if err != nil || m != memory || c != control || strings.Contains(out.Coverage.TruncationReason, "memory_changed_during_recall") {
		t.Fatalf("policy-only fixture moved watermarks: before=%d/%d after=%d/%d err=%v coverage=%+v", memory, control, m, c, err, out.Coverage)
	}
}

func TestRecallRerankCountsFinalPolicyDropsPerQuery(t *testing.T) {
	ctx := context.Background()
	deny := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return model.ErrDenied
		}
		return nil
	}))
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha beta"})
	beliefBuild(t, h, model.GenerationBeliefVector)
	memory, control, err := h.store.MemoryWatermarks(ctx, owner, "personal")
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	reader := beliefHookReader{Service: h.service, after: func() {
		reads++
		if reads == 3 { // two pre-provider reads, then the final canonical read
			deny = true
		}
	}}
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(h.store, reader, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha", "beta"}, Strategy: model.StrategyDenseRerankV1})
	assertMemoryRerank(t, out, err)
	assertAccountingWatermarks(t, h, memory, control, out)
	rc := out.Coverage.Rerank
	if !reflect.DeepEqual(rr.queries, []string{"alpha", "beta"}) || reads != 3 || len(out.Items) != 0 || out.Status != "partial_index" {
		t.Fatalf("wrong policy boundary: queries=%v reads=%d out=%+v", rr.queries, reads, out)
	}
	if rc.CandidatesPooled != 2 || rc.CandidatesSubmitted != 2 || rc.PostFiltered != 2 || rc.DroppedStale != 0 || rc.DroppedDenied != 0 || rc.DroppedDeleted != 0 || rc.DroppedStatus != 0 {
		t.Fatalf("two submitted pairs were not counted independently: %+v", rc)
	}
}

func TestRecallRerankCountsPreProviderDenialPerQuery(t *testing.T) {
	ctx := context.Background()
	deny := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return model.ErrDenied
		}
		return nil
	}))
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha beta"})
	beliefBuild(t, h, model.GenerationBeliefVector)
	memory, control, err := h.store.MemoryWatermarks(ctx, owner, "personal")
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	reader := beliefHookReader{Service: h.service, after: func() {
		reads++
		if reads == 2 { // beta's text was prepared, but its provider call must not happen
			deny = true
		}
	}}
	rr := &memoryReranker{Reranker: rrfake.New()}
	e, err := retrieval.NewWithReranker(h.store, reader, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha", "beta"}, Strategy: model.StrategyDenseRerankV1})
	assertMemoryRerank(t, out, err)
	assertAccountingWatermarks(t, h, memory, control, out)
	rc := out.Coverage.Rerank
	if !reflect.DeepEqual(rr.queries, []string{"alpha"}) || len(out.Items) != 0 || out.Status != "partial_index" || rc.Usage.Calls == nil || *rc.Usage.Calls != 1 {
		t.Fatalf("denied second query reached provider: queries=%v out=%+v", rr.queries, out)
	}
	// beta is a pre-call denial; alpha is a separate submitted pair removed at
	// final preparation. Counting either twice violates the explicit expectations.
	if rc.CandidatesPooled != 2 || rc.CandidatesSubmitted != 1 || rc.DroppedDenied != 1 || rc.DroppedStale != 0 || rc.DroppedDeleted != 0 || rc.DroppedStatus != 0 || rc.PostFiltered != 1 {
		t.Fatalf("pre-call and post-call pair accounting conflated: %+v", rc)
	}
}

func TestRecallRerankBudgetCutsDoNotCountAsPolicyDrops(t *testing.T) {
	for _, cut := range []string{"items", "tokens"} {
		t.Run(cut, func(t *testing.T) {
			ctx := context.Background()
			deniedID := ""
			h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
				if deniedID != "" && r.Operation == policy.MemoryHistory && r.ObjectID == deniedID {
					return model.ErrDenied
				}
				return nil
			}))
			first := rememberBelief(t, h, model.BeliefWrite{RequestID: "first", Statement: "first"})
			denied := rememberBelief(t, h, model.BeliefWrite{RequestID: "denied", Statement: "denied"})
			last := rememberBelief(t, h, model.BeliefWrite{RequestID: "last", Statement: "last"})
			beliefBuild(t, h, model.GenerationBeliefVector)
			arm := false
			rr := &memoryReranker{Reranker: rrfake.New(), override: func(q string, docs []string, scores []float64, usage model.RerankUsage) ([]float64, model.RerankUsage, error) {
				for i, doc := range docs {
					scores[i] = map[string]float64{"first": 1, "denied": .5, "last": 0}[doc]
				}
				if arm && q == "beta" { // every pair was submitted; only final policy changes
					deniedID = denied.ID
				}
				return scores, usage, nil
			}}
			e, err := retrieval.NewWithReranker(h.store, h.service, fake.New(), rr, rerankProfile(rr, model.StrategyDenseRerankV1), nil)
			if err != nil {
				t.Fatal(err)
			}
			req := model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha", "beta"}, Strategy: model.StrategyDenseRerankV1}
			baseline, err := e.Recall(ctx, owner, req)
			assertMemoryRerank(t, baseline, err)
			if len(baseline.Items) != 3 || baseline.Items[0].Ref != first || baseline.Items[1].Ref != denied || baseline.Items[2].Ref != last {
				t.Fatalf("unrestricted fixture order: %+v", baseline)
			}
			firstBytes, err := json.Marshal(baseline.Items[0])
			if err != nil {
				t.Fatal(err)
			}
			if cut == "items" {
				req.MaxItems = 1
			} else {
				req.MaxTokens = len(firstBytes)
			}
			memory, control, err := h.store.MemoryWatermarks(ctx, owner, "personal")
			if err != nil {
				t.Fatal(err)
			}
			arm = true
			out, err := e.Recall(ctx, owner, req)
			assertMemoryRerank(t, out, err)
			assertAccountingWatermarks(t, h, memory, control, out)
			rc := out.Coverage.Rerank
			if out.Status != "matches" || len(out.Items) != 1 || out.Items[0].Ref != first || out.Limits.ItemsEmitted != 1 || out.Limits.TokensEmitted != len(firstBytes) || !strings.Contains(out.Coverage.TruncationReason, cut) || !strings.Contains(out.Coverage.TruncationReason, "protected_candidates") {
				t.Fatalf("budget and policy cuts did not both occur: %+v", out)
			}
			// Six submitted pairs: two emitted, two denied, two cut by budget.
			// Only the denied pair occurrences count as PostFiltered.
			if rc.CandidatesPooled != 6 || rc.CandidatesSubmitted != 6 || rc.PostFiltered != 2 || rc.DroppedDenied != 0 || rc.DroppedStale != 0 || rc.DroppedDeleted != 0 || rc.DroppedStatus != 0 {
				t.Fatalf("output budget counted as policy filtering: %+v", rc)
			}
		})
	}
}
