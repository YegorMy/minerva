package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/adapters/chatgpt"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

var owner = model.Auth{Principal: "synthetic-retrieval-test", Owner: true, Writable: true}

type harness struct {
	root    string
	service *minerva.Service
	store   *sqlite.Store
	engine  *retrieval.Engine
	input   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWithGate(t, nil)
}

func newHarnessWithGate(t *testing.T, gate policy.Gate) *harness {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, root, blobs, gate)
	if err != nil {
		t.Fatal(err)
	}
	service, err := minerva.New(store, store, blobs, chatgpt.New())
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	h := &harness{root: root, service: service, store: store, input: filepath.Join(t.TempDir(), "conversations.json")}
	h.engine = retrieval.New(store, service, fake.New())
	h.importFixture(t, "base")
	return h
}

func TestHostReadPolicyPreventsEmbeddingAndFiltersHits(t *testing.T) {
	deniedID := ""
	denyRebuild := false
	h := newHarnessWithGate(t, policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if (r.Operation == policy.SourceRead && r.ObjectID == deniedID && deniedID != "") || (denyRebuild && r.Operation == policy.IndexRebuild) {
			return errors.New("host denial")
		}
		return nil
	}))
	h.build(t, model.GenerationLexical)
	old := h.build(t, model.GenerationVector)
	ref, err := h.service.LookupCurrent(context.Background(), owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	deniedID = ref.EventID
	r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range r.Hits {
		for _, span := range hit.Spans {
			if span.EventID == deniedID {
				t.Fatal("denied source escaped final filter")
			}
		}
	}
	calls := 0
	engine := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	_, err = engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, ExpectedActive: old.ID})
	if !errors.Is(err, model.ErrDenied) || calls != 0 {
		t.Fatalf("denied text sent to embedder: calls=%d err=%v", calls, err)
	}
	deniedID = ""
	denyRebuild = true
	r, err = h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"})
	if err != nil || r.Status != "matches" {
		t.Fatalf("read requires rebuild authority: %s %v", r.Status, err)
	}
}

func (h *harness) importFixture(t *testing.T, name string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../testdata/eval/m0a", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(h.input, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = h.service.ImportPath(context.Background(), owner, "chatgpt", "eval-synthetic", "personal", h.input); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) build(t *testing.T, kind model.GenerationKind) model.GenerationManifest {
	t.Helper()
	gen, err := h.engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: kind, Projection: retrieval.DefaultProjection()})
	if err != nil {
		t.Fatal(err)
	}
	if gen.State != model.GenerationReady || gen.Documents == nil || *gen.Documents == 0 {
		t.Fatalf("not complete: %+v", gen)
	}
	return gen
}

func TestRealStoreBuildHybridExactSpansAndBudgets(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationLexical)
	h.build(t, model.GenerationVector)
	r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "памятях", MaxItems: 20, MaxTokens: 8192, Strategy: model.StrategyHybridRRFV1})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "matches" || len(r.Hits) == 0 || r.Coverage.Snapshot == "" {
		t.Fatalf("%+v", r)
	}
	lexical := false
	for _, hit := range r.Hits {
		for _, route := range hit.Routes {
			if route == "lexical" {
				lexical = true
			}
		}
		for _, span := range hit.Spans {
			q, err := h.service.OpenSpan(context.Background(), owner, span)
			if err != nil || q.Text == "" {
				t.Fatalf("bad source ref: %v", err)
			}
		}
	}
	if !lexical {
		t.Fatal("inflected query did not use lexical projection")
	}
	if r.Limits.ItemsEmitted != len(r.Hits) || r.Limits.TokensEmitted <= 0 || r.Limits.TokensEmitted > 8192 || r.Limits.Tokenizer != "utf8-bytes@1" {
		t.Fatalf("bad budget: %+v", r.Limits)
	}
	limited, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "API_07", MaxTokens: 1, Strategy: model.StrategyHybridRRFV1})
	if err != nil {
		t.Fatal(err)
	}
	if len(limited.Hits) != 0 || limited.Status != "budget_exhausted" || !limited.Coverage.Truncated || limited.Coverage.NoContinuation == "" {
		t.Fatalf("bad limited result: %+v", limited)
	}
	for _, req := range []model.SearchEvidenceRequest{{SpaceID: "personal", Query: "x", Provider: "chatgpt"}, {SpaceID: "personal", Query: "x", Role: "user"}, {SpaceID: "personal", Query: "x", Continuation: "unsupported"}} {
		if _, err := h.engine.Search(context.Background(), owner, req); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("unsupported request accepted: %v", err)
		}
	}
}

func TestBudgetPreservesRankedPrefix(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationLexical)
	req := model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"}
	full, err := h.engine.Search(context.Background(), owner, req)
	if err != nil || len(full.Hits) < 2 {
		t.Fatalf("fixture: %+v %v", full, err)
	}
	first, _ := json.Marshal(full.Hits[0])
	second, _ := json.Marshal(full.Hits[1])
	if len(second) >= len(first) {
		t.Fatalf("fixture needs smaller lower rank: %d >= %d", len(second), len(first))
	}
	req.MaxTokens = len(first) - 1
	limited, err := h.engine.Search(context.Background(), owner, req)
	if err != nil || len(limited.Hits) != 0 || limited.Status != "budget_exhausted" || limited.Coverage.TruncationReason != "tokens" {
		t.Fatalf("lower rank skipped the budget-blocked first hit: %+v %v", limited, err)
	}
}

type hookIndex struct {
	storage.IndexStore
	beforePublish func()
}

func (s hookIndex) PublishGeneration(ctx context.Context, auth model.Auth, space, gen, expected string, seal model.Seal) error {
	if s.beforePublish != nil {
		s.beforePublish()
	}
	return s.IndexStore.PublishGeneration(ctx, auth, space, gen, expected, seal)
}

func TestChangedCorpusBeforePublishKeepsPreviousActive(t *testing.T) {
	h := newHarness(t)
	old := h.build(t, model.GenerationLexical)
	index := hookIndex{IndexStore: h.store, beforePublish: func() { h.importFixture(t, "revised") }}
	engine := retrieval.New(index, h.service, fake.New())
	gen, err := engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical, Projection: retrieval.DefaultProjection(), ExpectedActive: old.ID})
	if !errors.Is(err, model.ErrConflict) || gen.State != model.GenerationFailed {
		t.Fatalf("mixed build accepted: %+v %v", gen, err)
	}
	active, err := h.store.ActiveGeneration(context.Background(), owner, "personal", model.GenerationLexical)
	if err != nil || active.ID != old.ID {
		t.Fatal("previous active lost")
	}
	r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "память"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Hits) != 0 || r.Status != "partial_index" {
		t.Fatalf("stale hits leaked or lag hidden: %+v", r)
	}
}

type hookEmbedder struct {
	embed.Embedder
	hook     func()
	failure  error
	badShape bool
}

func (e hookEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if e.hook != nil {
		e.hook()
	}
	if e.failure != nil {
		return nil, model.Usage{}, e.failure
	}
	v, u, err := e.Embedder.Embed(ctx, kind, texts)
	if e.badShape && len(v) > 0 {
		v[0] = v[0][:1]
	}
	return v, u, err
}

func TestEmbeddingFailuresKeepLexicalAndNeverPublishPartial(t *testing.T) {
	h := newHarness(t)
	h.build(t, model.GenerationLexical)
	old := h.build(t, model.GenerationVector)
	failing := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), failure: errors.New("PRIVATE_PROVIDER_INPUT")})
	gen, err := failing.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Projection: retrieval.DefaultProjection(), ExpectedActive: old.ID})
	if err == nil || gen.State != model.GenerationFailed || strings.Contains(err.Error(), "PRIVATE_PROVIDER_INPUT") {
		t.Fatalf("unsafe/accepted failure: %v", err)
	}
	active, err := h.store.ActiveGeneration(context.Background(), owner, "personal", model.GenerationVector)
	if err != nil || active.ID != old.ID {
		t.Fatal("failed build replaced active")
	}
	r, err := failing.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyHybridRRFV1})
	if err != nil || r.Status != "matches" {
		t.Fatalf("lexical lost: %+v %v", r, err)
	}
	failed := false
	for _, route := range r.Coverage.Routes {
		if route.Name == "vector" && route.Status == "failed" {
			failed = true
		}
		if strings.Contains(route.Detail, "PRIVATE_PROVIDER_INPUT") {
			t.Fatal("provider input leaked")
		}
	}
	if !failed {
		t.Fatal("vector failure hidden")
	}
	bad := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), badShape: true})
	if _, err := bad.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Projection: retrieval.DefaultProjection(), ExpectedActive: old.ID}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad vector shape accepted: %v", err)
	}
}

func TestDeleteDuringEmbeddingCannotReintroduceSource(t *testing.T) {
	h := newHarness(t)
	old := h.build(t, model.GenerationVector)
	ref, err := h.service.LookupCurrent(context.Background(), owner, model.LookupKey{Provider: "chatgpt", Origin: "eval-synthetic", Space: "personal", ConversationExternalID: "conv-eval", EventExternalID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	event, err := h.service.OpenSource(context.Background(), owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	del := hookEmbedder{Embedder: fake.New(), hook: func() {
		if !deleted {
			deleted = true
			if _, err := h.service.DeleteArtifact(context.Background(), owner, event.ArtifactID); err != nil {
				t.Fatal(err)
			}
		}
	}}
	engine := retrieval.New(h.store, h.service, del)
	gen, err := engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Projection: retrieval.DefaultProjection(), ExpectedActive: old.ID})
	if err == nil || gen.State != model.GenerationFailed {
		t.Fatalf("late vectors accepted: %+v %v", gen, err)
	}
	r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory"})
	if err != nil || len(r.Hits) != 0 {
		t.Fatalf("deleted source leaked: %+v %v", r, err)
	}
}

func TestCancellationMarksRealGenerationFailed(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), hook: cancel})
	gen, err := engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, Projection: retrieval.DefaultProjection()})
	if !errors.Is(err, context.Canceled) || gen.State != model.GenerationFailed {
		t.Fatalf("cancel: %+v %v", gen, err)
	}
	stored, err := h.store.OpenGeneration(context.Background(), owner, "personal", gen.ID)
	if err != nil || stored.State != model.GenerationFailed {
		t.Fatal("failure marker used cancelled context")
	}
}
