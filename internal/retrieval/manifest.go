package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"sort"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/YegorMy/minerva/storage"
)

const maxManifestChunks = 100000
const maxManifestBytes = 64 << 20

type manifestCollector struct {
	manifest model.ChunkManifest
	bytes    int
}

func newManifestCollector(space string, projection model.ProjectionProfile, corpus, control int64) *manifestCollector {
	return &manifestCollector{manifest: model.ChunkManifest{
		Schema: model.ChunkManifestSchema, SpaceID: space, Projection: projection,
		CorpusWatermark: corpus, ControlWatermark: control, Chunks: []model.ChunkDescriptor{},
	}}
}

func (c *manifestCollector) add(d model.IndexDocument) error {
	entry := model.ChunkDescriptor{DocumentID: d.ID, SourceSpans: append([]model.SpanRef(nil), d.SourceSpans...), SourceSHA256: d.SourceSHA256, LexicalSHA256: d.LexicalSHA256}
	b, err := json.Marshal(entry)
	if err != nil {
		return model.ErrInvalid
	}
	if len(c.manifest.Chunks) >= maxManifestChunks || c.bytes+len(b) > maxManifestBytes {
		return fmt.Errorf("chunk manifest limit exceeded: %w", errOversized)
	}
	c.bytes += len(b)
	c.manifest.Chunks = append(c.manifest.Chunks, entry)
	return nil
}

func (c *manifestCollector) finish() (model.ChunkManifest, error) {
	sort.Slice(c.manifest.Chunks, func(i, j int) bool { return c.manifest.Chunks[i].DocumentID < c.manifest.Chunks[j].DocumentID })
	c.manifest.SHA256 = model.ChunkManifestSHA256(c.manifest)
	return c.manifest, c.manifest.Validate()
}

// Manifest plans a v3 bucketed digest without retaining chunk descriptors.
func (e *Engine) Manifest(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifestSummary, error) {
	h := newManifestStream()
	summary, err := e.scanManifest(ctx, auth, space, projection, h.add, true)
	if err != nil {
		return model.ChunkManifestSummary{}, err
	}
	if summary.SHA256 != "" {
		return summary, nil
	}
	return h.finish(summary)
}

// InspectChunks retains the bounded v1 inventory for scope inspection in the lab.
func (e *Engine) InspectChunks(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifest, error) {
	c := newManifestCollector(space, projection, 0, 0)
	summary, err := e.scanManifest(ctx, auth, space, projection, c.add, false)
	if err != nil {
		return model.ChunkManifest{}, err
	}
	c.manifest.Projection = summary.Projection
	c.manifest.CorpusWatermark, c.manifest.ControlWatermark = summary.CorpusWatermark, summary.ControlWatermark
	return c.finish()
}

// scanManifest shares the projector and epoch checks between planning and inspection.
func (e *Engine) scanManifest(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile, add func(model.IndexDocument) error, useReceipt bool) (model.ChunkManifestSummary, error) {
	var empty model.ChunkManifestSummary
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if e.store == nil || space == "" {
		return empty, model.ErrInvalid
	}
	if err := policy.Authorize(ctx, nil, policy.Request{Auth: auth, SpaceID: space, Operation: policy.IndexRebuild}); err != nil {
		return empty, err
	}
	if reflect.DeepEqual(projection, model.ProjectionProfile{}) {
		projection = DefaultProjection()
	}
	projector, err := NewProjector(projection)
	if err != nil {
		return empty, err
	}
	if useReceipt {
		m, current, err := e.evidenceBase(ctx, auth, space, model.GenerationLexical)
		if err != nil {
			return empty, err
		}
		if current && m.ManifestSHA256 != "" && m.ProjectionProfileID == projector.profile.ID && m.Documents != nil {
			return model.ChunkManifestSummary{Schema: model.ChunkManifestStreamSchema, SpaceID: space, Projection: projector.profile, CorpusWatermark: m.CorpusWatermark, ControlWatermark: m.ControlWatermark, Chunks: *m.Documents, SHA256: m.ManifestSHA256}, nil
		}
	}
	corpus, control, err := e.store.Watermarks(ctx, auth, space)
	if err != nil {
		return empty, err
	}
	summary := model.ChunkManifestSummary{Schema: model.ChunkManifestStreamSchema, SpaceID: space, Projection: projector.profile, CorpusWatermark: corpus, ControlWatermark: control}
	cur := model.SourceCursor{}
	scan := func(cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error) {
		return e.store.ScanSources(ctx, auth, space, cur, lim)
	}
	for {
		batch, err := scanEvidence(cur, scan)
		if err != nil {
			return empty, err
		}
		if batch.CorpusWatermark != corpus || batch.ControlWatermark != control {
			return empty, model.ErrConflict
		}
		for _, source := range batch.Items {
			if source.Oversized {
				return empty, errOversized
			}
			if source.SpaceID != space {
				return empty, model.ErrDenied
			}
			chunks, err := projector.Chunks(ctx, source)
			if err != nil {
				return empty, err
			}
			for _, chunk := range chunks {
				if err := add(chunk.Document); err != nil {
					return empty, err
				}
			}
		}
		if batch.Next == nil {
			break
		}
		if batch.Next.AfterEventID <= cur.AfterEventID {
			return empty, fmt.Errorf("non-progressing source cursor: %w", model.ErrInvalid)
		}
		cur = *batch.Next
	}
	afterCorpus, afterControl, err := e.store.Watermarks(ctx, auth, space)
	if err != nil {
		return empty, err
	}
	if afterCorpus != corpus || afterControl != control {
		return empty, model.ErrConflict
	}
	return summary, nil
}

// VerifyManifest recomputes the active receipt from the physical descriptors on
// a WAL snapshot. A concurrent publication or stale epoch is a retryable conflict.
func (e *Engine) VerifyManifest(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (int64, error) {
	changes, ok := e.store.(storage.EvidenceChanges)
	if !ok {
		return 0, model.ErrInvalid
	}
	m, err := e.ActiveGeneration(ctx, auth, space, kind)
	if err != nil {
		return 0, err
	}
	// Migration clears v2 receipts until the first v3 publication.
	if m.ManifestSHA256 == "" {
		return 0, model.ErrConflict
	}
	p, err := e.store.OpenProjectionProfile(ctx, auth, space, m.ProjectionProfileID)
	if err != nil {
		return 0, err
	}
	h := newManifestStream()
	saved, err := changes.WalkEvidenceDescriptors(ctx, auth, space, m.ID, h.add)
	if err != nil {
		return h.count, err
	}
	got, err := h.finish(model.ChunkManifestSummary{SpaceID: space, Projection: p, CorpusWatermark: m.CorpusWatermark, ControlWatermark: m.ControlWatermark})
	if err != nil {
		return h.count, err
	}
	if _, ok := h.buckets[0]; !ok {
		h.buckets[0] = emptyBucketZero
	}
	if !maps.Equal(saved, h.buckets) || m.Documents == nil || got.Chunks != *m.Documents || got.SHA256 != m.ManifestSHA256 {
		return h.count, model.ErrManifestMismatch
	}
	return h.count, nil
}
