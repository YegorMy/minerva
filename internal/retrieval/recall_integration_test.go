package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func rememberBelief(t *testing.T, h *harness, w model.BeliefWrite) model.MemoryRef {
	t.Helper()
	if w.SpaceID == "" {
		w.SpaceID = "personal"
	}
	if w.Basis == "" {
		w.Basis = model.BasisUnsupported
	}
	if w.Status == "" {
		w.Status = model.StatusActive
	}
	if w.RecordKind == "" {
		w.RecordKind = model.RecordFact
	}
	r, err := h.service.Remember(context.Background(), owner, w)
	if err != nil {
		t.Fatal(err)
	}
	return r.Ref
}

func beliefBuild(t *testing.T, h *harness, kind model.GenerationKind) model.GenerationManifest {
	t.Helper()
	g, err := h.engine.BuildBeliefs(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestRecallCurrentMetadataStatusesAndSharedBudget(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	date := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	statuses := []string{model.StatusActive, model.StatusDisputed, model.StatusCompleted, model.StatusCandidate, model.StatusRetracted, model.StatusSuperseded, model.StatusArchived, model.StatusExpired}
	for _, status := range statuses {
		rememberBelief(t, h, model.BeliefWrite{RequestID: status, Statement: "общая память и alpha", Status: status, Attribution: model.AttributionAssistant, Scope: model.Scope{Note: "only the editor"}, ValidUntil: &date})
	}
	g := beliefBuild(t, h, model.GenerationBeliefLexical)
	if g.MemoryWatermark != 8 || g.ProjectionProfileID == retrieval.DefaultProjection().ID {
		t.Fatalf("belief generation %+v", g)
	}
	r, err := h.service.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{" alpha ", "память", "alpha"}})
	if err != nil || r.Status != "matches" || len(r.Items) != 3 {
		t.Fatalf("recall %+v %v", r, err)
	}
	total := 0
	for _, it := range r.Items {
		if it.Resolution != "full" || it.Text != "общая память и alpha" || it.Distance != nil || it.DistanceExact || it.DistanceReason != "position_unknown" || it.Attribution != model.AttributionAssistant || it.Basis != model.BasisUnsupported || it.ValidUntil == nil || !it.ValidUntil.Equal(date) || it.Scope.Note != "only the editor" || it.Freshness != model.FreshnessCurrent {
			t.Fatalf("lost metadata: %+v", it)
		}
		b, _ := json.Marshal(it)
		total += len(b)
	}
	if r.Limits.TokensEmitted != total || r.Limits.ItemsEmitted != 3 || r.Limits.Tokenizer != "utf8-bytes@1" {
		t.Fatalf("budget %+v", r.Limits)
	}
	r2, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"память", "alpha"}})
	if err != nil || r2.Coverage.Snapshot != r.Coverage.Snapshot {
		t.Fatalf("normalized snapshot differs: %v", err)
	}
	smallest := model.MaxRecallTokens
	for _, it := range r.Items {
		b, _ := json.Marshal(it)
		smallest = min(smallest, len(b))
	}
	for _, lim := range []int{smallest - 1, smallest} {
		b, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"память", "alpha"}, MaxTokens: lim})
		want := 0
		if lim == smallest {
			want = 1
		}
		if err != nil || len(b.Items) != want || !b.Coverage.Truncated || b.Coverage.NoContinuation == "" || b.Limits.TokensEmitted > lim {
			t.Fatalf("whole-item budget %+v %v", b, err)
		}
	}
	custom, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Statuses: []string{model.StatusCandidate}})
	if err != nil || len(custom.Items) != 1 || custom.Items[0].Status != model.StatusCandidate {
		t.Fatalf("explicit status %+v %v", custom, err)
	}
}

func TestRecallLagFreshnessAndUnsupportedStrategies(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha old"})
	rememberBelief(t, h, model.BeliefWrite{RequestID: "b", Statement: "alpha derived", Basis: model.BasisInferred, Premises: []model.MemoryRef{a}})
	old := beliefBuild(t, h, model.GenerationBeliefLexical)
	rememberBelief(t, h, model.BeliefWrite{ID: a.ID, ExpectedRevision: 1, RequestID: "a2", Statement: "beta new"})
	r, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 0 || r.Status != "partial_index" || r.Coverage.Layers[0].Status != "lagging" || !strings.Contains(r.Coverage.TruncationReason, "stale") {
		t.Fatalf("stale output %+v %v", r, err)
	}
	newg, err := h.engine.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical, ExpectedActive: old.ID})
	if err != nil {
		t.Fatal(err)
	}
	r, err = h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"beta"}})
	if err != nil || len(r.Items) != 1 || r.Items[0].Ref.Revision != 2 || r.Coverage.Routes[0].GenerationID != newg.ID {
		t.Fatalf("new head %+v %v", r, err)
	}
	for _, strategy := range []model.SearchStrategy{model.StrategyDenseIdentifierPriorityV1} {
		_, err = h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: strategy})
		if !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("unsupported strategy %s: %v", strategy, err)
		}
	}
}

type beliefHookReader struct {
	*minerva.Service
	after func()
}

func (r beliefHookReader) OpenMemory(ctx context.Context, a model.Auth, ref model.MemoryRef) (model.MemoryView, error) {
	v, err := r.Service.OpenMemory(ctx, a, ref)
	if r.after != nil {
		r.after()
	}
	return v, err
}

func TestBeliefBuildAndRecallRecheckPreparedAccess(t *testing.T) {
	ctx := context.Background()
	deny := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return errors.New("deny")
		}
		return nil
	}))
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha private"})
	beliefBuild(t, h, model.GenerationBeliefLexical)
	reader := beliefHookReader{Service: h.service, after: func() { deny = true }}
	e := retrieval.New(h.store, reader, fake.New())
	r, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 0 || !r.Coverage.Truncated {
		t.Fatalf("prepared text escaped final check %+v %v", r, err)
	}
	deny = false
	calls := 0
	e = retrieval.New(h.store, reader, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	g, err := e.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector})
	if err == nil || calls != 0 || g.State != model.GenerationFailed {
		t.Fatalf("prepared text sent: %+v err=%v calls=%d", g, err, calls)
	}
}

func TestRecallDenseFailureDoesNotFallBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "alpha memory"})
	beliefBuild(t, h, model.GenerationBeliefLexical)
	beliefBuild(t, h, model.GenerationBeliefVector)
	e := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), failure: errors.New("provider must not leak private text")})
	r, err := e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 0 || r.Status != "route_failed" || r.Coverage.Strategy != model.StrategyDenseOnlyV1 || r.Coverage.Routes[0].Status != model.RouteStatusDisabled {
		t.Fatalf("auto fallback %+v %v", r, err)
	}
	r, err = e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}, Strategy: model.StrategyHybridRRFV1})
	if err != nil || len(r.Items) != 1 || r.Status != "matches" || r.Coverage.Routes[1].Status != "failed" {
		t.Fatalf("hybrid hides partial failure %+v %v", r, err)
	}
	plain := newHarness(t)
	plain.build(t, model.GenerationLexical)
	r, err = plain.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"memory"}})
	if err != nil || len(r.Items) != 0 || r.Status != "route_unavailable" {
		t.Fatalf("source fallback %+v %v", r, err)
	}
}

func TestRecallFreshnessBudgetAndMovingMemory(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: "base"})
	rememberBelief(t, h, model.BeliefWrite{RequestID: "b", Statement: "needle derived", Basis: model.BasisInferred, Premises: []model.MemoryRef{a}})
	beliefBuild(t, h, model.GenerationBeliefLexical)
	if err := h.store.SetFreshnessBudget(model.FreshnessBudget{MaxNodes: 1}); err != nil {
		t.Fatal(err)
	}
	r, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"needle"}})
	if err != nil || len(r.Items) != 0 || r.Status != "partial_index" || !strings.Contains(r.Coverage.TruncationReason, "unverified") {
		t.Fatalf("unverified text %+v %v", r, err)
	}
	if err := h.store.SetFreshnessBudget(model.FreshnessBudget{}); err != nil {
		t.Fatal(err)
	}
	once := false
	e := retrieval.New(h.store, beliefHookReader{Service: h.service, after: func() {
		if !once {
			once = true
			rememberBelief(t, h, model.BeliefWrite{RequestID: "new", Statement: "unrelated concurrent write"})
		}
	}}, fake.New())
	r, err = e.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"needle"}})
	if err != nil || len(r.Items) != 0 || r.Status != "partial_index" || !strings.Contains(r.Coverage.TruncationReason, "memory_changed_during_recall") {
		t.Fatalf("moving snapshot %+v %v", r, err)
	}
}

func TestBeliefProjectionNeverTruncatesAndRejectsUnknownCompleteness(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rememberBelief(t, h, model.BeliefWrite{RequestID: "a", Statement: strings.Repeat("x", 100)})
	old := beliefBuild(t, h, model.GenerationBeliefLexical)
	p := retrieval.DefaultBeliefProjection()
	p.ID = ""
	p.Params.MaxChunkBytes = 32
	g, err := h.engine.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical, Projection: p, ExpectedActive: old.ID})
	if err == nil || g.State != model.GenerationFailed {
		t.Fatalf("oversized built %+v %v", g, err)
	}
	active, err := h.service.ActiveBeliefGeneration(ctx, owner, "personal", model.GenerationBeliefLexical)
	if err != nil || active.ID != old.ID {
		t.Fatal("failed build replaced active")
	}
	deny := true
	h2 := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.MemoryHistory && r.ObjectID != "" {
			return errors.New("deny")
		}
		return nil
	}))
	rememberBelief(t, h2, model.BeliefWrite{RequestID: "a", Statement: "private"})
	g, err = h2.engine.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical})
	if !errors.Is(err, model.ErrDenied) || g.State != model.GenerationFailed {
		t.Fatalf("unknown completeness published %+v %v", g, err)
	}
}

func TestBeliefRootsProtectRecallAndProviderAndDeletionRebuild(t *testing.T) {
	ctx := context.Background()
	deniedID := ""
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == deniedID && deniedID != "" {
			return errors.New("denied source")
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
	a := rememberBelief(t, h, model.BeliefWrite{RequestID: "root", Statement: "alpha source", Basis: model.BasisReported, Evidence: []model.EvidenceRef{{Event: &model.SourceRef{EventID: src.EventID, Revision: src.Revision}}}})
	rememberBelief(t, h, model.BeliefWrite{RequestID: "derived", Statement: "alpha derived", Basis: model.BasisInferred, Premises: []model.MemoryRef{a}})
	old := beliefBuild(t, h, model.GenerationBeliefLexical)
	deniedID = src.EventID
	r, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 0 || !r.Coverage.Truncated {
		t.Fatalf("denied root leaked %+v %v", r, err)
	}
	calls := 0
	e := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	g, err := e.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector})
	if !errors.Is(err, model.ErrDenied) || calls != 0 || g.State != model.GenerationFailed {
		t.Fatalf("denied root embedded %+v %v calls %d", g, err, calls)
	}
	deniedID = ""
	if _, err := h.service.DeleteArtifact(ctx, owner, event.ArtifactID); err != nil {
		t.Fatal(err)
	}
	g, err = h.engine.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical, ExpectedActive: old.ID})
	if err != nil || g.Documents == nil || *g.Documents != 0 {
		t.Fatalf("known-ineligible prevents rebuild %+v %v", g, err)
	}
	r, err = h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 0 || r.Status != "no_matches_in_searched_slice" {
		t.Fatalf("deleted root %+v %v", r, err)
	}
}

func TestBeliefBuildDeletionDuringEmbeddingAndCancellation(t *testing.T) {
	for _, cancelCase := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete", true: "cancel"}[cancelCase], func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			src, err := h.service.LookupCurrent(ctx, owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
			if err != nil {
				t.Fatal(err)
			}
			event, err := h.service.OpenSource(ctx, owner, model.SourceRef{EventID: src.EventID, Revision: src.Revision})
			if err != nil {
				t.Fatal(err)
			}
			rememberBelief(t, h, model.BeliefWrite{RequestID: "root", Statement: "alpha source", Basis: model.BasisReported, Evidence: []model.EvidenceRef{{Event: &model.SourceRef{EventID: src.EventID, Revision: src.Revision}}}})
			old := beliefBuild(t, h, model.GenerationBeliefVector)
			e := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), hook: func() {
				if cancelCase {
					cancel()
				} else if _, err := h.service.DeleteArtifact(ctx, owner, event.ArtifactID); err != nil {
					t.Fatal(err)
				}
			}})
			g, err := e.BuildBeliefs(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefVector, ExpectedActive: old.ID})
			if err == nil || g.State != model.GenerationFailed {
				t.Fatalf("late publish %+v %v", g, err)
			}
			stored, readErr := h.store.OpenGeneration(context.Background(), owner, "personal", g.ID)
			if readErr != nil || stored.State != model.GenerationFailed {
				t.Fatalf("failed marker %+v %v", stored, readErr)
			}
			active, readErr := h.store.ActiveGeneration(context.Background(), owner, "personal", model.GenerationBeliefVector)
			if readErr != nil || active.ID != old.ID {
				t.Fatal("failed build replaced active")
			}
		})
	}
}

func TestRecallCarriesTimePrecision(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	inst := time.Date(2026, 3, 5, 10, 11, 12, 0, time.UTC)
	rememberBelief(t, h, model.BeliefWrite{RequestID: "p", Statement: "precise alpha", ValidFrom: &day, ValidFromPrecision: model.PrecisionDay, OccurredAt: &inst, OccurredAtPrecision: model.PrecisionInstant})
	rememberBelief(t, h, model.BeliefWrite{RequestID: "l", Statement: "legacy alpha", ValidFrom: &day})
	beliefBuild(t, h, model.GenerationBeliefLexical)
	r, err := h.engine.Recall(ctx, owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"alpha"}})
	if err != nil || len(r.Items) != 2 {
		t.Fatalf("recall %+v %v", r, err)
	}
	for _, it := range r.Items {
		switch it.Text {
		case "precise alpha":
			if it.ValidFromPrecision != model.PrecisionDay || it.OccurredAtPrecision != model.PrecisionInstant || it.ValidUntilPrecision != "" {
				t.Fatalf("precision lost in recall: %+v", it)
			}
			b, _ := json.Marshal(it)
			if !strings.Contains(string(b), `"valid_from_precision":"day"`) {
				t.Fatalf("recall JSON lacks precision: %s", b)
			}
		case "legacy alpha":
			if it.ValidFromPrecision != "" || it.ValidFrom == nil {
				t.Fatalf("a legacy time must not gain a precision: %+v", it)
			}
		default:
			t.Fatalf("unexpected item %q", it.Text)
		}
	}
}
