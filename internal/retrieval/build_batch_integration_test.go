package retrieval_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/embed/fake"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/retrieval"
	"github.com/YegorMy/minerva/model"
)

// countingEmbedder wraps the fake embedder and records every Embed call.
type countingEmbedder struct {
	embed.Embedder
	mu     sync.Mutex
	sizes  []int
	failOn int // 1-based call number to fail; 0 never
}

func (c *countingEmbedder) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	c.mu.Lock()
	c.sizes = append(c.sizes, len(texts))
	n := len(c.sizes)
	c.mu.Unlock()
	if c.failOn == n {
		return nil, model.Usage{}, errors.New("PRIVATE_PROVIDER_INPUT")
	}
	return c.Embedder.Embed(ctx, kind, texts)
}

func (c *countingEmbedder) calls() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.sizes...)
}

func eventText(i int, filler string) string {
	// Several distinct words per event keep fake bag-of-words vectors from colliding.
	return fmt.Sprintf("evt%04dx marker%04dy alpha%dq beta%dr gamma%ds delta%dt eps%du %s", i, i, i*7, i*13, i*17, i*19, i*23, filler)
}

// importLinearEvents imports one synthetic conversation of n single-part user events.
func (h *harness) importLinearEvents(t *testing.T, n int, text func(int) string) {
	t.Helper()
	type msg struct {
		ID         string         `json:"id"`
		Author     map[string]any `json:"author"`
		CreateTime int64          `json:"create_time"`
		Content    map[string]any `json:"content"`
	}
	type node struct {
		ID       string   `json:"id"`
		Parent   *string  `json:"parent"`
		Children []string `json:"children"`
		Message  *msg     `json:"message"`
	}
	mapping := map[string]node{}
	prev := "root"
	mapping["root"] = node{ID: "root"}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("m%d", i)
		p := prev
		mapping[id] = node{ID: id, Parent: &p, Message: &msg{ID: id, Author: map[string]any{"role": "user"}, CreateTime: 1793491200 + int64(i),
			Content: map[string]any{"content_type": "text", "parts": []string{text(i)}}}}
		r := mapping[prev]
		r.Children = []string{id}
		mapping[prev] = r
		prev = id
	}
	data, err := json.Marshal([]any{map[string]any{"id": "conv-batch", "title": "batch", "mapping": mapping}})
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

func (h *harness) planChunks(t *testing.T) int {
	t.Helper()
	plan, err := h.engine.Manifest(context.Background(), owner, "personal", model.ProjectionProfile{})
	if err != nil {
		t.Fatal(err)
	}
	return int(plan.Chunks)
}

func sum(xs []int) (s int) {
	for _, x := range xs {
		s += x
	}
	return s
}

func buildVector(t *testing.T, h *harness, emb embed.Embedder, req model.BuildRequest) (model.GenerationManifest, error) {
	t.Helper()
	req.SpaceID, req.Kind = "personal", model.GenerationVector
	return retrieval.New(h.store, h.service, emb).Build(context.Background(), owner, req)
}

func TestBuildBatchesShortEventsIntoOneEmbedCall(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 70, func(i int) string { return eventText(i, "short") })
	total := h.planChunks(t)
	if total < 70 || total > 256 {
		t.Fatalf("unexpected corpus size %d", total)
	}
	emb := &countingEmbedder{Embedder: fake.New()}
	gen, err := buildVector(t, h, emb, model.BuildRequest{})
	if err != nil || gen.State != model.GenerationReady || *gen.Documents != int64(total) || *gen.Vectors != int64(total) {
		t.Fatalf("build: %+v %v", gen, err)
	}
	if got := emb.calls(); len(got) != 1 || got[0] != total {
		t.Fatalf("embed calls %v, want one call of %d", got, total)
	}
	t.Logf("embed calls: %v", emb.calls())
}

func batchEventID(i int) string {
	return app.EventID("personal", "chatgpt", "eval-synthetic", "conv-batch", fmt.Sprintf("m%d", i))
}

// importLargeAndSmall imports two events: the one at index large is above the scan
// batch budget, the other follows it in the order the caller's scan reads.
func (h *harness) importLargeAndSmall(t *testing.T, large int) (largeID, smallID string) {
	t.Helper()
	h.importLinearEvents(t, 2, func(i int) string {
		if i == large {
			return strings.Repeat(" ", 9<<20) + "large-source-marker"
		}
		return "small-source-marker"
	})
	return batchEventID(large), batchEventID(1 - large)
}

// planBoth plans the scope and checks that the plan holds chunks of both events.
func (h *harness) planBoth(t *testing.T, largeID, smallID string) model.ChunkManifestSummary {
	t.Helper()
	ctx := context.Background()
	plan, err := h.engine.Manifest(ctx, owner, "personal", model.ProjectionProfile{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	inventory, err := h.engine.InspectChunks(ctx, owner, "personal", model.ProjectionProfile{})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	planned := map[string]bool{}
	for _, chunk := range inventory.Chunks {
		planned[chunk.SourceSpans[0].EventID] = true
	}
	if !planned[largeID] || !planned[smallID] || int64(len(inventory.Chunks)) != plan.Chunks {
		t.Fatalf("plan: large %v, small %v, %d of %d chunks", planned[largeID], planned[smallID], len(inventory.Chunks), plan.Chunks)
	}
	return plan
}

func TestEvidencePlanAndBuildReadSourceAboveBatchBudget(t *testing.T) {
	h := newHarness(t)
	// The full scan reads by event ID: the large event takes the lower one.
	large := 0
	if batchEventID(1) < batchEventID(0) {
		large = 1
	}
	largeID, smallID := h.importLargeAndSmall(t, large)
	plan := h.planBoth(t, largeID, smallID)
	for _, kind := range []model.GenerationKind{model.GenerationLexical, model.GenerationVector} {
		gen, err := h.engine.Build(context.Background(), owner, model.BuildRequest{
			SpaceID: "personal", Kind: kind, ExpectedManifestSHA256: plan.SHA256,
		})
		if err != nil || gen.State != model.GenerationReady || gen.Documents == nil || *gen.Documents != plan.Chunks {
			t.Fatalf("build %s: %+v %v", kind, gen, err)
		}
	}
}

func TestIncrementalEvidenceBuildReadsSourceAboveBatchBudget(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	kinds := []model.GenerationKind{model.GenerationLexical, model.GenerationVector}
	active := map[model.GenerationKind]string{}
	// A delta build replays into the third copy: publish, then warm two more.
	for _, kind := range kinds {
		for i := range 3 {
			gen, err := h.engine.Build(ctx, owner, model.BuildRequest{SpaceID: "personal", Kind: kind, ExpectedActive: active[kind], Incremental: true, WarmCopy: i > 0})
			if err != nil {
				t.Fatalf("warm %s: %v", kind, err)
			}
			active[kind] = gen.ID
		}
	}
	// The delta scan reads in import order, so the large event goes first.
	largeID, smallID := h.importLargeAndSmall(t, 0)
	changed, err := h.store.ScanChangedSources(ctx, owner, "personal", 0, model.SourceCursor{}, model.ScanLimits{MaxItems: 32, MaxBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, source := range changed.Items {
		if source.Ref.EventID == largeID || source.Ref.EventID == smallID {
			order = append(order, source.Ref.EventID)
		}
	}
	if len(order) != 2 || order[0] != largeID {
		t.Fatalf("journal order %v, want the large event %s first", order, largeID)
	}
	plan := h.planBoth(t, largeID, smallID)
	for _, kind := range kinds {
		gen, err := h.engine.Build(ctx, owner, model.BuildRequest{
			SpaceID: "personal", Kind: kind, ExpectedActive: active[kind], Incremental: true, ExpectedManifestSHA256: plan.SHA256,
		})
		if err != nil || !gen.Incremental || gen.State != model.GenerationReady || gen.Documents == nil || *gen.Documents != plan.Chunks {
			t.Fatalf("incremental build %s: %+v %v", kind, gen, err)
		}
	}
}

func TestBuildFlushesAtChunkCapAndKeepsVectorAlignment(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 300, func(i int) string { return eventText(i, "short") })
	total := h.planChunks(t)
	emb := &countingEmbedder{Embedder: fake.New()}
	gen, err := buildVector(t, h, emb, model.BuildRequest{})
	if err != nil || gen.State != model.GenerationReady || *gen.Documents != int64(total) || *gen.Vectors != int64(total) {
		t.Fatalf("build: %+v %v", gen, err)
	}
	want := []int{256, total - 256}
	if got := emb.calls(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("embed calls %v, want %v", got, want)
	}
	t.Logf("embed calls: %v", emb.calls())
	// Alignment: a dense-only search for an event's exact text puts that event first.
	// Include events on both sides of the 256 boundary.
	for _, i := range []int{0, 5, 120, 250, 255, 260, 299} {
		q := eventText(i, "short")
		r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: q, MaxItems: 3,
			Strategy: model.StrategyDenseOnlyV1, VectorGeneration: gen.ID})
		if err != nil || len(r.Hits) == 0 || len(r.Hits[0].Spans) == 0 {
			t.Fatalf("search %d: %+v %v", i, r, err)
		}
		got, err := h.service.OpenSpan(context.Background(), owner, r.Hits[0].Spans[0])
		if err != nil || !strings.Contains(got.Text, fmt.Sprintf("evt%04dx", i)) {
			t.Fatalf("event %d: top span %q %v", i, got.Text, err)
		}
	}
}

func TestBuildFlushesAtByteCap(t *testing.T) {
	h := newHarness(t)
	filler := strings.Repeat("lorem ", 1000) // ~6000 bytes: below the 8192 window, well under the chunk cap
	h.importLinearEvents(t, 400, func(i int) string { return eventText(i, filler) })
	proj := retrieval.DefaultProjection()
	proj.Params.MaxChunkBytes = 8192
	proj.ID = model.ProjectionProfileID(proj)
	plan, err := h.engine.Manifest(context.Background(), owner, "personal", proj)
	if err != nil {
		t.Fatal(err)
	}
	// Expected batches by the documented rule, from the manifest's chunk sizes: the
	// manifest does not expose text length, so recompute from the known event size.
	size := len(eventText(0, filler))
	perFlush := (1 << 20) / size
	if perFlush >= 256 || perFlush < 2 {
		t.Fatalf("test sizing broken: %d per flush", perFlush)
	}
	total := int(plan.Chunks)
	var want []int
	for rest := total; rest > 0; {
		n := min(rest, perFlush)
		want = append(want, n)
		rest -= n
	}
	emb := &countingEmbedder{Embedder: fake.New()}
	gen, err := buildVector(t, h, emb, model.BuildRequest{Projection: proj})
	if err != nil || gen.State != model.GenerationReady || *gen.Documents != int64(total) {
		t.Fatalf("build: %+v %v", gen, err)
	}
	// The base fixture chunks are tiny, so they may shift one boundary; require the
	// byte cap (not the chunk cap) to drive flushing and every chunk to be embedded.
	got := emb.calls()
	if sum(got) != total || len(got) < 3 {
		t.Fatalf("embed calls %v, total %d", got, total)
	}
	for _, n := range got[:len(got)-1] {
		if n >= 256 || n < perFlush {
			t.Fatalf("flush of %d chunks not byte-cap driven (per flush ~%d): %v", n, perFlush, got)
		}
	}
	t.Logf("embed calls: %v (naive want %v)", got, want)
}

func TestBuildEmbedFailureOnSecondFlushKeepsOldActive(t *testing.T) {
	h := newHarness(t)
	old := h.build(t, model.GenerationVector)
	h.importLinearEvents(t, 300, func(i int) string { return eventText(i, "short") })
	emb := &countingEmbedder{Embedder: fake.New(), failOn: 2}
	gen, err := buildVector(t, h, emb, model.BuildRequest{ExpectedActive: old.ID})
	if err == nil || gen.State != model.GenerationFailed {
		t.Fatalf("expected failed build: %+v %v", gen, err)
	}
	if strings.Contains(err.Error(), "PRIVATE_PROVIDER_INPUT") {
		t.Fatal("provider error leaked")
	}
	if got := emb.calls(); len(got) != 2 {
		t.Fatalf("embed calls %v, want exactly 2", got)
	}
	active, err := h.store.ActiveGeneration(context.Background(), owner, "personal", model.GenerationVector)
	if err != nil || active.ID != old.ID || active.ID == gen.ID {
		t.Fatalf("active changed: %+v %v", active, err)
	}
	r, err := h.engine.Search(context.Background(), owner, model.SearchEvidenceRequest{SpaceID: "personal", Query: "memory", Strategy: model.StrategyDenseOnlyV1})
	if err != nil || r.Status != "matches" {
		t.Fatalf("old generation not searchable: %+v %v", r, err)
	}
}

func TestBuildPinnedManifestAcrossPagesWithBatching(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 100, func(i int) string { return eventText(i, "short") }) // > 3 scan pages of 32
	plan, err := h.engine.Manifest(context.Background(), owner, "personal", model.ProjectionProfile{})
	if err != nil {
		t.Fatal(err)
	}
	emb := &countingEmbedder{Embedder: fake.New()}
	gen, err := buildVector(t, h, emb, model.BuildRequest{ExpectedManifestSHA256: plan.SHA256})
	if err != nil || gen.State != model.GenerationReady || *gen.Documents != plan.Chunks {
		t.Fatalf("pinned build: %+v %v", gen, err)
	}
	if got := emb.calls(); len(got) != 1 || got[0] != int(plan.Chunks) {
		t.Fatalf("embed calls %v across pages", got)
	}
	t.Logf("embed calls: %v", emb.calls())
	bad, err := buildVector(t, h, &countingEmbedder{Embedder: fake.New()}, model.BuildRequest{ExpectedActive: gen.ID, ExpectedManifestSHA256: strings.Repeat("0", 64)})
	if !errors.Is(err, model.ErrConflict) || bad.State != model.GenerationFailed {
		t.Fatalf("wrong digest accepted: %+v %v", bad, err)
	}
	active, err := h.store.ActiveGeneration(context.Background(), owner, "personal", model.GenerationVector)
	if err != nil || active.ID != gen.ID {
		t.Fatalf("old active lost: %+v %v", active, err)
	}
}

func TestBuildLexicalManyEventsNoEmbedding(t *testing.T) {
	h := newHarness(t)
	h.importLinearEvents(t, 300, func(i int) string { return eventText(i, "short") })
	total := h.planChunks(t)
	emb := &countingEmbedder{Embedder: fake.New()}
	gen, err := retrieval.New(h.store, h.service, emb).Build(context.Background(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical})
	if err != nil || gen.State != model.GenerationReady || *gen.Documents != int64(total) {
		t.Fatalf("lexical build: %+v %v", gen, err)
	}
	if got := emb.calls(); len(got) != 0 {
		t.Fatalf("lexical build embedded: %v", got)
	}
}
