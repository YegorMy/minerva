package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// DefaultBeliefProjection indexes a whole Statement, never slices off its scope or
// negation. Metadata is returned canonically by Recall, not mixed into search text.
func DefaultBeliefProjection() model.ProjectionProfile {
	p := DefaultProjection()
	p.Name, p.Version, p.Chunker = "ru-en-belief-statement", "1", "whole-statement@1"
	p.Params.MaxChunkBytes, p.Params.OverlapBytes = 64<<10, 0
	p.ID = model.ProjectionProfileID(p)
	return p
}

func newBeliefProjector(p model.ProjectionProfile) (*Projector, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	want := DefaultBeliefProjection()
	if p.Name != want.Name || p.Version != want.Version || p.Chunker != want.Chunker || p.Tokenizer != want.Tokenizer || p.Normalizer != want.Normalizer || !reflect.DeepEqual(p.Stemmers, want.Stemmers) || !p.Params.KeepIdentifiers || !p.Params.KeepNegation || p.Params.OverlapBytes != 0 || p.Params.MaxChunkBytes < 4 || p.Params.MaxChunkBytes > 64<<10 {
		return nil, fmt.Errorf("unsupported belief projection: %w", model.ErrInvalid)
	}
	p.ID = model.ProjectionProfileID(p)
	p.Stemmers = append([]string(nil), p.Stemmers...)
	return &Projector{profile: p}, nil
}

func beliefChunk(p *Projector, space string, item model.BeliefBatchItem) (Chunk, error) {
	if err := item.Validate(); err != nil {
		return Chunk{}, err
	}
	if item.Oversized {
		return Chunk{}, errOversized
	}
	b := item.Belief
	if b.SpaceID != space {
		return Chunk{}, model.ErrDenied
	}
	if len(b.Statement) > p.profile.Params.MaxChunkBytes {
		return Chunk{}, errOversized
	}
	if b.Statement == "" {
		return Chunk{}, model.ErrInvalid
	}
	lex, err := p.Normalize(b.Statement)
	if err != nil {
		return Chunk{}, err
	}
	r := item.Ref
	d := model.IndexDocument{Memory: &r, Roots: item.Roots, ProjectionProfileID: p.profile.ID, LexicalText: lex, LexicalSHA256: hashText(lex), SourceSHA256: hashText(b.Statement)}
	d.ID = model.IndexDocumentID(d)
	return Chunk{Document: d, Source: b.Statement}, nil
}

// BuildBeliefs builds a complete, same-watermark scan. Known-ineligible heads can
// be omitted; a denied/unverified/unknown-status head makes completeness unknown.
// No storage transaction spans a provider call. The canonical reader rechecks
// access to every prepared Statement immediately before its embedding batch.
func (e *Engine) BuildBeliefs(ctx context.Context, auth model.Auth, req model.BuildRequest) (gen model.GenerationManifest, err error) {
	if err = ctx.Err(); err != nil {
		return gen, err
	}
	if e.store == nil || e.beliefSource == nil || e.beliefReader == nil || req.SpaceID == "" {
		return gen, model.ErrInvalid
	}
	if err = policy.Authorize(ctx, nil, policy.Request{Auth: auth, SpaceID: req.SpaceID, Operation: policy.IndexRebuild}); err != nil {
		return gen, err
	}
	if req.Kind != model.GenerationBeliefLexical && req.Kind != model.GenerationBeliefVector {
		return gen, model.ErrInvalid
	}
	if req.ExpectedManifestSHA256 != "" {
		return gen, fmt.Errorf("source chunk manifest is unsupported for beliefs: %w", model.ErrInvalid)
	}
	if reflect.DeepEqual(req.Projection, model.ProjectionProfile{}) {
		req.Projection = DefaultBeliefProjection()
	}
	p, err := newBeliefProjector(req.Projection)
	if err != nil {
		return gen, err
	}
	var ep model.EmbeddingProfile
	vector := req.Kind == model.GenerationBeliefVector
	if vector {
		ep, err = embeddingProfile(e.embedder)
		if err != nil {
			return gen, err
		}
	}
	if err = e.store.PutProjectionProfile(ctx, auth, p.profile); err != nil {
		return gen, err
	}
	if vector {
		if err = e.store.PutEmbeddingProfile(ctx, auth, ep); err != nil {
			return gen, err
		}
	}
	gen, err = e.store.BeginGeneration(ctx, auth, req.SpaceID, req.Kind, p.profile.ID, ep.ID)
	if err != nil {
		return gen, err
	}
	published := false
	defer func() {
		if err == nil || published {
			return
		}
		reason := "belief_build_failed"
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			reason = "cancelled"
		case errors.Is(err, model.ErrConflict):
			reason = "memory_or_active_changed"
		case errors.Is(err, errOversized):
			reason = "oversized_belief"
		case errors.Is(err, model.ErrDenied):
			reason = "belief_scan_incomplete"
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if markErr := e.store.FailGeneration(cleanup, auth, req.SpaceID, gen.ID, reason); markErr != nil {
			err = errors.Join(err, errors.New("generation failure marker failed"))
			return
		}
		gen.State, gen.FailReason = model.GenerationFailed, reason
	}()
	seal := model.Seal{}
	var pending buildBuffer
	flush := func() error {
		if len(pending.docs) == 0 {
			return nil
		}
		if err := e.store.PutDocuments(ctx, auth, req.SpaceID, gen.ID, pending.docs); err != nil {
			return err
		}
		seal.Documents += int64(len(pending.docs))
		if vector {
			for i, d := range pending.docs {
				v, err := e.beliefReader.OpenMemory(ctx, auth, *d.Memory)
				if err != nil {
					return err
				}
				if v.Belief == nil || v.Freshness == model.FreshnessUnavailable || v.Freshness == model.FreshnessUnverified || v.Head != d.Memory.Revision || v.Belief.ID != d.Memory.ID || v.Belief.Revision != d.Memory.Revision || v.Belief.SpaceID != req.SpaceID || v.Belief.Statement != pending.raw[i] {
					return model.ErrConflict
				}
			}
			refs := make([]model.MemoryRef, len(pending.docs))
			for i, d := range pending.docs {
				refs[i] = *d.Memory
			}
			checks, err := e.beliefSource.FilterCurrentMemory(ctx, auth, req.SpaceID, refs)
			if err != nil {
				return err
			}
			if len(checks) != len(refs) {
				return model.ErrInvalid
			}
			for i, check := range checks {
				if check.Ref != refs[i] {
					return model.ErrInvalid
				}
				if check.Head != refs[i].Revision || (check.Freshness != model.FreshnessCurrent && check.Freshness != model.FreshnessStale) {
					return model.ErrConflict
				}
			}
			memory, control, err := e.beliefSource.MemoryWatermarks(ctx, auth, req.SpaceID)
			if err != nil {
				return err
			}
			if memory != gen.MemoryWatermark || control != gen.ControlWatermark {
				return model.ErrConflict
			}
			vs, err := e.embedded(ctx, ep, embed.KindDocument, pending.raw)
			if err != nil {
				return err
			}
			if err = e.store.PutVectors(ctx, auth, req.SpaceID, gen.ID, pending.ids, vs); err != nil {
				return err
			}
			seal.Vectors += int64(len(vs))
		}
		pending = buildBuffer{}
		return nil
	}
	cur := model.BeliefCursor{}
	for {
		batch, err := e.beliefSource.ScanBeliefs(ctx, auth, req.SpaceID, cur, model.ScanLimits{MaxItems: 8, MaxBytes: 4 << 20})
		if err != nil {
			return gen, err
		}
		if batch.MemoryWatermark != gen.MemoryWatermark || batch.ControlWatermark != gen.ControlWatermark {
			return gen, model.ErrConflict
		}
		if batch.Skipped < 0 || batch.Ineligible < 0 {
			return gen, model.ErrInvalid
		}
		if batch.Skipped > 0 {
			return gen, fmt.Errorf("belief scan completeness unknown: %w", model.ErrDenied)
		}
		for _, item := range batch.Items {
			chunk, err := beliefChunk(p, req.SpaceID, item)
			if err != nil {
				return gen, err
			}
			encoded, err := json.Marshal(chunk.Document)
			if err != nil {
				return gen, err
			}
			n := len(encoded) + len(chunk.Source)
			if len(pending.docs) > 0 && (len(pending.docs) >= buildBatchMaxChunks || pending.bytes+n > buildBatchMaxBytes) {
				if err := flush(); err != nil {
					return gen, err
				}
			}
			pending.docs = append(pending.docs, chunk.Document)
			pending.raw = append(pending.raw, chunk.Source)
			pending.ids = append(pending.ids, chunk.Document.ID)
			pending.bytes += n
		}
		if batch.Next == nil {
			if err := flush(); err != nil {
				return gen, err
			}
			seal.ScanComplete = true
			break
		}
		if batch.Next.AfterBeliefID <= cur.AfterBeliefID {
			return gen, fmt.Errorf("non-progressing belief cursor: %w", model.ErrInvalid)
		}
		cur = *batch.Next
	}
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
	}
	return stored, nil
}
