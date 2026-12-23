package retrieval_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

func TestManifestPinsLexicalAndVectorBuildsWithoutText(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	plan, err := h.engine.Manifest(ctx, owner, "personal", model.ProjectionProfile{})
	if err != nil || plan.Validate() != nil || plan.Chunks == 0 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	inventory, err := h.engine.InspectChunks(ctx, owner, "personal", plan.Projection)
	if err != nil || int64(len(inventory.Chunks)) != plan.Chunks || inventory.SHA256 == plan.SHA256 {
		t.Fatalf("inventory/v3 plan: %+v %v", inventory, err)
	}
	paged := retrieval.New(&changingScan{IndexStore: h.store, pageSize: 1}, h.service, fake.New())
	pagedPlan, err := paged.Manifest(ctx, owner, "personal", plan.Projection)
	if err != nil || pagedPlan.SHA256 != plan.SHA256 {
		t.Fatal("digest depends on scan page size", err)
	}
	for _, d := range inventory.Chunks {
		q, err := h.service.OpenSpan(ctx, owner, d.SourceSpans[0])
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(q.Text))
		if d.SourceSHA256 != hex.EncodeToString(sum[:]) {
			t.Fatal("manifest source bytes differ from public span")
		}
	}
	// Planning creates neither a generation nor a persisted profile.
	if _, err := h.store.ActiveGeneration(ctx, owner, "personal", model.GenerationLexical); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("planning changed active index", err)
	}
	if _, err := h.store.OpenProjectionProfile(ctx, owner, "personal", plan.Projection.ID); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("planning persisted a profile", err)
	}
	for _, kind := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		gen, err := h.engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: kind, ExpectedManifestSHA256: plan.SHA256})
		if err != nil || gen.Documents == nil || *gen.Documents != plan.Chunks {
			t.Fatalf("build %s: %+v %v", kind, gen, err)
		}
		again, err := h.engine.Manifest(ctx, owner, "personal", plan.Projection)
		if err != nil || again.SHA256 != plan.SHA256 {
			t.Fatal("index changed source plan", err)
		}
	}
	old, err := h.store.ActiveGeneration(ctx, owner, "personal", model.GenerationLexical)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := h.engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical, ExpectedActive: old.ID, ExpectedManifestSHA256: inventory.SHA256})
	if !errors.Is(err, model.ErrConflict) || bad.State != model.GenerationFailed {
		t.Fatalf("wrong manifest accepted: %+v %v", bad, err)
	}
	active, err := h.store.ActiveGeneration(ctx, owner, "personal", model.GenerationLexical)
	if err != nil || active.ID != old.ID {
		t.Fatal("failed manifest replaced active", err)
	}
}

type changingScan struct {
	storage.IndexStore
	pageSize int
	after    func()
}

func (s *changingScan) ScanSources(ctx context.Context, auth model.Auth, space string, cur model.SourceCursor, limits model.ScanLimits) (model.SourceBatch, error) {
	if s.pageSize > 0 {
		limits.MaxItems = s.pageSize
	}
	b, err := s.IndexStore.ScanSources(ctx, auth, space, cur, limits)
	if err == nil && s.after != nil {
		fn := s.after
		s.after = nil
		fn()
	}
	return b, err
}

func TestManifestRejectsMixedEpochAndStaleExpectedDigest(t *testing.T) {
	for _, size := range []int{0, 1} {
		t.Run(map[int]string{0: "change_after_final_page", 1: "change_between_pages"}[size], func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			oldPlan, err := h.engine.Manifest(ctx, owner, "personal", model.ProjectionProfile{})
			if err != nil {
				t.Fatal(err)
			}
			store := &changingScan{IndexStore: h.store, pageSize: size, after: func() { h.importFixture(t, "revised") }}
			engine := retrieval.New(store, h.service, fake.New())
			if _, err := engine.Manifest(ctx, owner, "personal", model.ProjectionProfile{}); !errors.Is(err, model.ErrConflict) {
				t.Fatal("mixed source epoch planned", err)
			}
			if _, err := h.engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical, ExpectedManifestSHA256: oldPlan.SHA256}); !errors.Is(err, model.ErrConflict) {
				t.Fatal("stale plan published", err)
			}
		})
	}
}

func TestManifestDigestValidatedBeforeEmbedding(t *testing.T) {
	h := newHarness(t)
	calls := 0
	engine := retrieval.New(h.store, h.service, hookEmbedder{Embedder: fake.New(), hook: func() { calls++ }})
	for _, digest := range []string{"bad", strings.Repeat("A", 64), strings.Repeat("z", 64)} {
		gen, err := engine.Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector, ExpectedManifestSHA256: digest})
		if !errors.Is(err, model.ErrInvalid) || gen.ID != "" || calls != 0 {
			t.Fatalf("malformed digest made progress: %+v %v, calls=%d", gen, err, calls)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := engine.Manifest(ctx, owner, "personal", model.ProjectionProfile{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := engine.Manifest(context.Background(), model.Auth{Principal: "reader", Spaces: []string{"personal"}}, "personal", model.ProjectionProfile{}); !errors.Is(err, model.ErrDenied) {
		t.Fatal("reader planned owner index", err)
	}
}
