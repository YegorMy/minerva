package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"aluna/minerva/model"
	"aluna/minerva/policy"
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

// Manifest plans the complete source chunk set without embedding or writing an
// index. All pages and the final watermark check must agree on one source epoch.
func (e *Engine) Manifest(ctx context.Context, auth model.Auth, space string, projection model.ProjectionProfile) (model.ChunkManifest, error) {
	var empty model.ChunkManifest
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
	corpus, control, err := e.store.Watermarks(ctx, auth, space)
	if err != nil {
		return empty, err
	}
	collector := newManifestCollector(space, projector.profile, corpus, control)
	cur := model.SourceCursor{}
	for {
		batch, err := e.store.ScanSources(ctx, auth, space, cur, model.ScanLimits{MaxItems: 32, MaxBytes: 4 << 20})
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
				if err := collector.add(chunk.Document); err != nil {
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
	return collector.finish()
}
