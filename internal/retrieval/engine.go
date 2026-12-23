package retrieval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/rerank"
	"github.com/YegorMy/minerva/storage"
)

// EvidenceReader is implemented by minerva.Service, not storage.Repository
// (whose historical event read is named OpenEvent rather than OpenSource).
type EvidenceReader interface {
	OpenSource(context.Context, model.Auth, model.SourceRef) (model.Event, error)
	OpenSpan(context.Context, model.Auth, model.SpanRef) (model.SpanQuote, error)
	OpenConversation(context.Context, model.Auth, string) (model.Conversation, error)
	SearchSources(context.Context, model.Auth, model.SearchQuery) (model.SearchPage, error)
}

type BeliefReader interface {
	OpenMemory(context.Context, model.Auth, model.MemoryRef) (model.MemoryView, error)
}

type Engine struct {
	beliefSource      storage.BeliefIndexSource
	beliefReader      BeliefReader
	store             storage.IndexStore
	reader            EvidenceReader
	embedder          embed.Embedder
	reranker          rerank.Reranker
	searchProfile     model.SearchProfile
	observeCandidates func([]model.SpanRef)
}

func New(store storage.IndexStore, reader EvidenceReader, embedder embed.Embedder) *Engine {
	e := &Engine{store: store, reader: reader, embedder: embedder}
	e.beliefSource, _ = store.(storage.BeliefIndexSource)
	e.beliefReader, _ = reader.(BeliefReader)
	return e
}

// ActiveGeneration returns the active generation of (space, kind), or ErrNotFound.
func (e *Engine) ActiveGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error) {
	return e.store.ActiveGeneration(ctx, auth, space, kind)
}

var errEmbedding = errors.New("embedding unavailable or failed")
var errOversized = errors.New("oversized_source")

func embeddingProfile(e embed.Embedder) (model.EmbeddingProfile, error) {
	if e == nil {
		return model.EmbeddingProfile{}, errEmbedding
	}
	p := e.Profile()
	if err := p.Validate(); err != nil {
		return p, err
	}
	p.ID = model.EmbeddingProfileID(p)
	return p, nil
}

// validateVectors checks the adapter result before it reaches persistence or a
// query backend. Bad shape or norm must not silently change the embedding space.
func validateVectors(p model.EmbeddingProfile, vectors [][]float32, want int) error {
	if len(vectors) != want {
		return errVectorCount
	}
	for _, v := range vectors {
		if len(v) != p.Dimensions {
			return errVectorDimensions
		}
		var square float64
		for _, x := range v {
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				return errVectorNonfinite
			}
			square += float64(x) * float64(x)
		}
		if p.Metric == "cosine" && square == 0 {
			return errVectorZero
		}
		if p.Normalized && math.Abs(math.Sqrt(square)-1) > 1e-3 {
			return errVectorNorm
		}
	}
	return nil
}

func (e *Engine) embedded(ctx context.Context, p model.EmbeddingProfile, kind string, raw []string) ([][]float32, error) {
	current, err := embeddingProfile(e.embedder)
	if err != nil || current.ID != p.ID {
		return nil, errEmbedding
	}
	prep := p.DocumentPrep
	if kind == embed.KindQuery {
		prep = p.QueryPrep
	}
	texts := make([]string, len(raw))
	for i, t := range raw {
		texts[i] = prep + t
	}
	vectors, _, err := e.embedder.Embed(ctx, kind, texts)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errEmbedding
	} // never surface provider errors containing input text
	if err := validateVectors(p, vectors, len(raw)); err != nil {
		return nil, fmt.Errorf("invalid embedding result: %w", err)
	}
	return vectors, nil
}

// Build flushes one pending buffer that spans events and scan pages: it is
// written (and embedded, for vector builds) when the next chunk would exceed
// either cap. A single chunk above the byte cap is flushed alone. No config surface.
const (
	buildBatchMaxChunks = 256
	buildBatchMaxBytes  = 1 << 20
	// Canonical events include metadata; imported tool histories can exceed 4 MiB.
	evidenceScanMaxBytes = 8 << 20
	// The store's own scan ceiling: storage.Repository.ScanSources takes MaxBytes <= 256 MiB.
	evidenceEventMaxBytes = 256 << 20
)

// The store never loads an event above the batch budget: it arrives first and
// unloaded. It is read again alone, up to the store's own scan ceiling.
func scanEvidence(cur model.SourceCursor, scan func(model.SourceCursor, model.ScanLimits) (model.SourceBatch, error)) (model.SourceBatch, error) {
	batch, err := scan(cur, model.ScanLimits{MaxItems: 32, MaxBytes: evidenceScanMaxBytes})
	if err != nil || len(batch.Items) == 0 || !batch.Items[0].Oversized {
		return batch, err
	}
	return scan(cur, model.ScanLimits{MaxItems: 1, MaxBytes: evidenceEventMaxBytes})
}

type buildBuffer struct {
	docs  []model.IndexDocument
	raw   []string
	ids   []string
	bytes int
}

// Build never publishes an incomplete or mixed-watermark scan. Model calls run
// between short storage operations, never while holding a storage transaction.
func (e *Engine) Build(ctx context.Context, auth model.Auth, req model.BuildRequest) (gen model.GenerationManifest, err error) {
	pollCtx := ctx
	ctx, phase := ownertrace.StartPoll(pollCtx, "prepare", string(req.Kind))
	var seal model.Seal
	defer func() { phase.PollDone(seal.Documents, err) }()
	if err = ctx.Err(); err != nil {
		return gen, err
	}
	if e.store == nil || req.SpaceID == "" {
		return gen, model.ErrInvalid
	}
	if err = policy.Authorize(ctx, nil, policy.Request{Auth: auth, SpaceID: req.SpaceID, Operation: policy.IndexRebuild}); err != nil {
		return gen, err
	}
	if req.ExpectedManifestSHA256 != "" && !model.ValidSHA256Hex(req.ExpectedManifestSHA256) {
		return gen, model.ErrInvalid
	}
	if req.WarmCopy && !req.Incremental {
		return gen, model.ErrInvalid
	}
	if req.Kind != model.GenerationLexical && req.Kind != model.GenerationVector {
		return gen, model.ErrInvalid
	}
	if reflect.DeepEqual(req.Projection, model.ProjectionProfile{}) {
		req.Projection = DefaultProjection()
	}
	projector, err := NewProjector(req.Projection)
	if err != nil {
		return gen, err
	}
	var embedding model.EmbeddingProfile
	var inputPolicy string
	if req.Kind == model.GenerationVector {
		embedding, err = embeddingProfile(e.embedder)
		if err != nil {
			return gen, err
		}
		inputPolicy = embed.DocumentReusePolicy(e.embedder)
	}
	var donor model.GenerationManifest
	if req.ExpectedActive != "" && (req.Kind == model.GenerationLexical || inputPolicy != "") {
		base, current, err := e.evidenceBase(ctx, auth, req.SpaceID, req.Kind)
		if err != nil {
			return gen, err
		}
		if base.ID == req.ExpectedActive && base.EmbeddingProfileID == embedding.ID && base.EmbeddingInputPolicy == inputPolicy {
			if !req.WarmCopy && current && base.ProjectionProfileID == projector.profile.ID && base.ManifestSHA256 != "" && (req.ExpectedManifestSHA256 == "" || base.ManifestSHA256 == req.ExpectedManifestSHA256) {
				base.Unchanged = true
				return base, nil
			}
			if req.Kind == model.GenerationVector {
				donor = base
			}
		}
	}
	if err = e.store.PutProjectionProfile(ctx, auth, projector.profile); err != nil {
		return gen, err
	}
	if req.Kind == model.GenerationVector {
		if err = e.store.PutEmbeddingProfile(ctx, auth, embedding); err != nil {
			return gen, err
		}
	}
	changes, _ := e.store.(storage.EvidenceChanges)
	var since int64
	if req.Incremental && changes != nil {
		gen, since, err = changes.BeginEvidenceDelta(ctx, auth, req, projector.profile.ID, embedding.ID, inputPolicy)
		if err != nil {
			return gen, err
		}
	}
	delta := gen.ID != ""
	if !delta {
		gen, err = e.store.BeginGeneration(ctx, auth, req.SpaceID, req.Kind, projector.profile.ID, embedding.ID)
	}
	if err != nil {
		return gen, err
	}
	published := false
	defer func() {
		if err == nil || published {
			return
		}
		reason := "build_failed"
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			reason = "cancelled"
		case errors.Is(err, model.ErrConflict):
			reason = "source_or_active_changed"
		case errors.Is(err, model.ErrDeleted):
			reason = "source_deleted"
		case errors.Is(err, errOversized):
			reason = "oversized_source"
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if markErr := e.store.FailGeneration(cleanup, auth, req.SpaceID, gen.ID, reason); markErr != nil {
			err = errors.Join(err, errors.New("generation failure marker failed"))
			return
		}
		gen.State, gen.FailReason = model.GenerationFailed, reason
	}()
	collector := newManifestStream()
	seal = model.Seal{EmbeddingInputPolicy: inputPolicy, RetainSpare: req.Incremental && (req.Kind == model.GenerationLexical || inputPolicy != "")}
	var reused int64
	cur := model.SourceCursor{}
	var pending buildBuffer
	flush := func() error {
		if len(pending.docs) == 0 {
			return nil
		}
		if err := e.store.PutDocuments(ctx, auth, req.SpaceID, gen.ID, pending.docs); err != nil {
			return err
		}
		seal.Documents += int64(len(pending.docs))
		if req.Kind == model.GenerationVector {
			vectors, n, err := e.documentVectors(ctx, auth, embedding, donor, pending)
			if err != nil {
				return err
			}
			if err = e.store.PutVectors(ctx, auth, req.SpaceID, gen.ID, pending.ids, vectors); err != nil {
				return err
			}
			seal.Vectors += int64(len(vectors))
			reused += int64(n)
		}
		pending = buildBuffer{}
		return nil
	}
	scan := func(cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error) {
		if delta {
			return changes.ScanChangedSources(ctx, auth, req.SpaceID, since, cur, lim)
		}
		return e.store.ScanSources(ctx, auth, req.SpaceID, cur, lim)
	}
	for {
		batch, scanErr := scanEvidence(cur, scan)
		if scanErr != nil {
			return gen, scanErr
		}
		if batch.CorpusWatermark != gen.CorpusWatermark || batch.ControlWatermark != gen.ControlWatermark {
			return gen, model.ErrConflict
		}
		for _, source := range batch.Items {
			if source.Oversized {
				return gen, errOversized
			}
			if source.SpaceID != req.SpaceID {
				return gen, model.ErrDenied
			}
			chunks, chunkErr := projector.Chunks(ctx, source)
			if chunkErr != nil {
				return gen, chunkErr
			}
			for _, chunk := range chunks {
				if !delta {
					if err = collector.add(chunk.Document); err != nil {
						return gen, err
					}
				}
				if len(pending.docs) > 0 && (len(pending.docs)+1 > buildBatchMaxChunks || pending.bytes+len(chunk.Source) > buildBatchMaxBytes) {
					if err = flush(); err != nil {
						return gen, err
					}
				}
				pending.docs = append(pending.docs, chunk.Document)
				pending.raw = append(pending.raw, chunk.Source)
				pending.ids = append(pending.ids, chunk.Document.ID)
				pending.bytes += len(chunk.Source)
			}
		}
		if batch.Next == nil {
			if err = flush(); err != nil {
				return gen, err
			}
			seal.ScanComplete = true
			break
		}
		if (delta && batch.Next.AfterChange <= cur.AfterChange) || (!delta && batch.Next.AfterEventID <= cur.AfterEventID) {
			return gen, fmt.Errorf("non-progressing source cursor: %w", model.ErrInvalid)
		}
		cur = *batch.Next
	}
	var retained []model.ManifestBucket
	var dirty []int
	if delta {
		phase.PollDone(seal.Documents, nil)
		ctx, phase = ownertrace.StartPoll(pollCtx, "manifest_delta", string(req.Kind))
		retained, dirty, err = changes.WalkChangedEvidenceDescriptors(ctx, auth, req.SpaceID, gen.ID, since, collector.add)
		if err != nil {
			return gen, err
		}
	}
	seal.ManifestBuckets = collector.updates(dirty, retained)
	manifest, manifestErr := collector.finish(model.ChunkManifestSummary{SpaceID: req.SpaceID, Projection: projector.profile, CorpusWatermark: gen.CorpusWatermark, ControlWatermark: gen.ControlWatermark})
	if manifestErr != nil {
		return gen, manifestErr
	}
	if req.ExpectedManifestSHA256 != "" && manifest.SHA256 != req.ExpectedManifestSHA256 {
		return gen, fmt.Errorf("chunk manifest changed: %w", model.ErrConflict)
	}
	seal.ManifestSHA256 = manifest.SHA256
	phase.PollDone(collector.count, nil)
	if delta {
		seal.Documents = manifest.Chunks
		if req.Kind == model.GenerationVector {
			seal.Vectors = seal.Documents
		}
	}
	ctx, phase = ownertrace.StartPoll(pollCtx, "publish", string(req.Kind))
	if err = e.store.PublishGeneration(ctx, auth, req.SpaceID, gen.ID, req.ExpectedActive, seal); err != nil {
		return gen, err
	}
	published = true
	gen.State = model.GenerationReady
	gen.Documents = &seal.Documents
	gen.Vectors = &seal.Vectors
	stored, readErr := e.store.OpenGeneration(ctx, auth, req.SpaceID, gen.ID)
	if readErr != nil {
		return gen, readErr
	} // returned manifest still identifies the published generation
	stored.Incremental = delta
	stored.ReusedVectors = reused
	return stored, nil
}
