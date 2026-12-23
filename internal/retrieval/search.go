package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/ownertrace"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

const candidateLimit = 512

type route struct {
	status    model.RouteStatus
	gen       *model.GenerationManifest
	projector *Projector
	embedding model.EmbeddingProfile
}

func (e *Engine) resolve(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind, id string) (r route, err error) {
	name := string(kind)
	if kind == model.GenerationBeliefLexical {
		name = "lexical"
	}
	if kind == model.GenerationBeliefVector {
		name = "vector"
	}
	r.status = model.RouteStatus{Name: name, Status: "unavailable", Detail: "no_generation"}
	if e.store == nil {
		return r, nil
	}
	var gen model.GenerationManifest
	if id == "" {
		gen, err = e.store.ActiveGeneration(ctx, auth, space, kind)
	} else {
		gen, err = e.store.OpenGeneration(ctx, auth, space, id)
	}
	if err != nil {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if errors.Is(err, model.ErrDenied) {
			return r, model.ErrDenied
		}
		if !errors.Is(err, model.ErrNotFound) {
			r.status.Status = "failed"
			r.status.Detail = "generation_read_failed"
		}
		return r, nil
	}
	if gen.Kind != kind || gen.SpaceID != space || (gen.State != model.GenerationReady && gen.State != model.GenerationRetired) {
		return r, fmt.Errorf("incompatible generation: %w", model.ErrInvalid)
	}
	r.gen = &gen
	r.status.GenerationID = gen.ID
	r.status.CorpusWatermark = gen.CorpusWatermark
	r.status.ControlWatermark = gen.ControlWatermark
	r.status.MemoryWatermark = gen.MemoryWatermark
	if kind == model.GenerationLexical || kind == model.GenerationBeliefLexical {
		r.status.ProfileID = gen.ProjectionProfileID
		var p model.ProjectionProfile
		p, err = e.store.OpenProjectionProfile(ctx, auth, space, gen.ProjectionProfileID)
		if err == nil {
			if kind == model.GenerationBeliefLexical {
				r.projector, err = newBeliefProjector(p)
			} else {
				r.projector, err = NewProjector(p)
			}
			if err == nil && r.projector.profile.ID != gen.ProjectionProfileID {
				err = model.ErrInvalid
			}
		}
	} else {
		r.status.ProfileID = gen.EmbeddingProfileID
		r.embedding, err = e.store.OpenEmbeddingProfile(ctx, auth, space, gen.EmbeddingProfileID)
		if err == nil {
			err = r.embedding.Validate()
			if err == nil && model.EmbeddingProfileID(r.embedding) != gen.EmbeddingProfileID {
				err = model.ErrInvalid
			}
		}
		if err == nil && kind == model.GenerationBeliefVector {
			var p model.ProjectionProfile
			p, err = e.store.OpenProjectionProfile(ctx, auth, space, gen.ProjectionProfileID)
			if err == nil {
				r.projector, err = newBeliefProjector(p)
				if err == nil && r.projector.profile.ID != gen.ProjectionProfileID {
					err = model.ErrInvalid
				}
			}
		}
		if err == nil {
			p, embedErr := embeddingProfile(e.embedder)
			if embedErr != nil || p.ID != gen.EmbeddingProfileID {
				r.status.Detail = "embedding_unavailable_or_incompatible"
				return r, nil
			}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if errors.Is(err, model.ErrDenied) {
			return r, model.ErrDenied
		}
		r.status.Status = "failed"
		r.status.Detail = "profile_unavailable_or_unsupported"
		return r, nil
	}
	r.status.Status = "ok"
	r.status.Detail = ""
	return r, nil
}

type candidate struct {
	span   model.SpanRef
	key    string
	score  float64
	routes []string
}

func spanKey(s model.SpanRef) string {
	// The optional diagnostic digest is not part of evidence location identity.
	s.PartSHA256 = ""
	b, _ := json.Marshal(s)
	return string(b)
}

func addCandidates(pool map[string]*candidate, hits []model.DocHit, routeName string) error {
	for _, h := range hits {
		if h.Rank <= 0 || len(h.Spans) == 0 {
			return model.ErrInvalid
		}
		for _, span := range h.Spans {
			if err := span.ValidateShape(); err != nil {
				return err
			}
		}
	}
	seen := map[string]bool{}
	for _, h := range hits {
		for _, span := range h.Spans {
			key := spanKey(span)
			if seen[key] {
				continue
			}
			seen[key] = true
			c := pool[key]
			if c == nil {
				c = &candidate{span: span, key: key}
				pool[key] = c
			}
			c.score += 1 / (60 + float64(h.Rank)) // reciprocal-rank fusion, fixed policy v1
			c.routes = append(c.routes, routeName)
		}
	}
	return nil
}

func (e *Engine) exact(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) ([]model.DocHit, bool, error) {
	page, err := e.reader.SearchSources(ctx, auth, model.SearchQuery{SpaceID: req.SpaceID, Text: req.Query, Limit: 100})
	if err != nil {
		return nil, false, err
	}
	hits := []model.DocHit{}
	truncated := page.Truncated
	for rank, hit := range page.Results {
		event, err := e.reader.OpenSource(ctx, auth, hit.Ref)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrDenied) {
				truncated = true
				continue
			}
			return nil, false, err
		}
		if hit.Ref.Revision <= 0 || event.Revision != hit.Ref.Revision || event.ID != hit.Ref.EventID {
			return nil, false, model.ErrInvalid
		}
		for partIndex, part := range event.Parts {
			if !model.IndexablePartKind(part.Kind) || part.Text == "" {
				continue
			}
			if len(hits) >= candidateLimit {
				truncated = true
				break
			}
			hits = append(hits, model.DocHit{Rank: rank + 1, Spans: []model.SpanRef{{EventID: event.ID, Revision: event.Revision, PartIndex: partIndex, Start: 0, End: len(part.Text)}}})
		}
		if len(hits) >= candidateLimit {
			break
		}
	}
	return hits, truncated, nil
}

// Search uses exact refs and immutable generation IDs. Its output token budget
// is explicitly model-independent: bytes of each serialized EvidenceHit object,
// excluding the response envelope. No source text is included in the response.
func (e *Engine) Search(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error) {
	out := model.SearchEvidenceResult{Hits: []model.EvidenceHit{}, Coverage: model.SearchCoverage{Routes: []model.RouteStatus{}, Layers: []model.LayerCoverage{}}}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	strategy, err := model.EffectiveStrategy(req.Strategy)
	if err != nil {
		return out, err
	}
	if err := policy.Check(auth, req.SpaceID, false); err != nil {
		return out, err
	}
	if e.store == nil || e.reader == nil {
		return out, fmt.Errorf("evidence index unavailable: %w", model.ErrInvalid)
	}
	if req.Provider != "" || req.Role != "" {
		return out, fmt.Errorf("unsupported_filter_m0b: %w", model.ErrInvalid)
	}
	if req.AutoContextID != "" && (strategy != model.StrategyRerankV1 || req.Scope != nil) {
		return out, model.InvalidField("auto_context_id needs the rerank-v1 strategy and no scope")
	}
	if req.Scope != nil {
		if err := req.Scope.Validate(); err != nil {
			return out, err
		}
		if !req.Scope.HasAnchor() {
			return out, model.InvalidField("scope requires conversation_id, source or memory; omit scope for a global search")
		}
		switch strategy {
		case model.StrategyAutoV1, model.StrategyDenseOnlyV1:
			strategy = model.StrategyDenseOnlyV1
		case model.StrategyRerankV1, model.StrategyDenseRerankV1:
			// Both candidate queries apply the scope before their top-k.
		default:
			return out, fmt.Errorf("strategy does not support scope: %w", model.ErrInvalid)
		}
	}
	if req.Continuation != "" {
		return out, fmt.Errorf("continuation unsupported in M0b: %w", model.ErrInvalid)
	}
	if strings.TrimSpace(req.Query) == "" || len(req.Query) > 4096 || !utf8.ValidString(req.Query) {
		return out, model.InvalidField("query must be nonblank UTF-8 text of at most 4096 bytes")
	}
	if req.MaxItems == 0 {
		req.MaxItems = 20
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = 8192
	}
	if req.MaxItems < 1 || req.MaxItems > 100 || req.MaxTokens < 1 || req.MaxTokens > 65536 {
		return out, model.InvalidField("max_items must be 0 to 100 and max_tokens 0 to 65536; 0 uses the default")
	}
	out.Limits = model.AppliedLimits{MaxItems: req.MaxItems, MaxTokens: req.MaxTokens, Tokenizer: "utf8-bytes@1"}
	if strategy == model.StrategyRerankV1 || strategy == model.StrategyDenseRerankV1 {
		return e.searchReranked(ctx, auth, req, out)
	}
	// Resolve once and retain this generation for the query. Only confirmed
	// absence permits auto to select hybrid; read/profile/provider failures do
	// not turn a vector request into a different retrieval policy.
	vec, err := e.resolve(ctx, auth, req.SpaceID, model.GenerationVector, req.VectorGeneration)
	if err != nil {
		return out, err
	}
	if strategy == model.StrategyAutoV1 {
		strategy = model.StrategyDenseOnlyV1
		if req.VectorGeneration == "" && vec.status.Status == "unavailable" && vec.status.Detail == "no_generation" {
			strategy = model.StrategyHybridRRFV1
		}
	}
	out.Coverage.Strategy = strategy
	var identifiers []string
	if strategy == model.StrategyDenseIdentifierPriorityV1 {
		identifiers = identifierTerms(req.Query)
	}
	lex := route{status: model.RouteStatus{Name: "lexical", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}}
	if strategy == model.StrategyHybridRRFV1 || len(identifiers) > 0 {
		lex, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationLexical, req.LexicalGeneration)
		if err != nil {
			return out, err
		}
	}
	beforeCorpus, beforeControl, err := e.store.Watermarks(ctx, auth, req.SpaceID)
	if err != nil {
		return out, err
	}
	pool := map[string]*candidate{}
	cutReasons := []string{}
	cut := func(reason string) {
		for _, r := range cutReasons {
			if r == reason {
				return
			}
		}
		cutReasons = append(cutReasons, reason)
	}
	exactStatus := model.RouteStatus{Name: "exact", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}
	if strategy == model.StrategyHybridRRFV1 {
		exactStatus = model.RouteStatus{Name: "exact", Status: "ok", ProfileID: "fts5-literal@1", CorpusWatermark: beforeCorpus, ControlWatermark: beforeControl}
		ownertrace.From(ctx).Stage("lexical")
		exactHits, exactCut, exactErr := e.exact(ctx, auth, req)
		if exactErr == nil {
			exactErr = addCandidates(pool, exactHits, "exact")
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(exactErr, model.ErrDenied) {
			return out, model.ErrDenied
		}
		if exactErr != nil {
			exactStatus.Status = "failed"
			exactStatus.Detail = "exact_route_failed"
		}
		if exactCut {
			cut("exact_candidates")
			if exactErr == nil {
				exactStatus.Status = "partial"
				exactStatus.Detail = "candidate_or_source_limit"
			}
		}
	}
	var identifierHits []model.DocHit
	for _, r := range []*route{&lex, &vec} {
		if r.status.Status != "ok" {
			continue
		}
		var page model.QueryPage
		var queryErr error
		if r == &lex {
			ownertrace.From(ctx).Stage("lexical")
			var normalized string
			limit := candidateLimit
			if strategy == model.StrategyDenseIdentifierPriorityV1 {
				normalized, limit = strings.Join(identifiers, " "), identifierCandidateLimit
			} else {
				normalized, queryErr = r.projector.evidenceLexicalQuery(req.Query)
			}
			if queryErr == nil && normalized != "" {
				page, queryErr = e.store.QueryLexical(ctx, auth, req.SpaceID, r.gen.ID, normalized, limit)
			} else if queryErr == nil {
				page.Exhausted = true
			}
		} else {
			var vectors [][]float32
			ownertrace.From(ctx).Stage("query_embed")
			vectors, queryErr = e.embedded(ctx, r.embedding, embed.KindQuery, []string{req.Query})
			if queryErr == nil {
				ownertrace.From(ctx).Stage("dense")
				if req.Scope != nil {
					page, queryErr = e.store.QueryScopedVectors(ctx, auth, req.SpaceID, r.gen.ID, vectors[0], candidateLimit, *req.Scope)
				} else {
					page, queryErr = e.store.QueryVectors(ctx, auth, req.SpaceID, r.gen.ID, vectors[0], candidateLimit)
				}
			}
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(queryErr, model.ErrDenied) {
			return out, model.ErrDenied
		}
		if queryErr == nil {
			if r == &lex && strategy == model.StrategyDenseIdentifierPriorityV1 {
				identifierHits = page.Hits
			} else {
				queryErr = addCandidates(pool, page.Hits, r.status.Name)
			}
		}
		if queryErr != nil {
			r.status.Status = "failed"
			r.status.Detail = "route_failed"
			continue
		}
		if !page.Exhausted {
			reason := r.status.Name + "_candidates"
			if r == &lex && strategy == model.StrategyDenseIdentifierPriorityV1 {
				reason = "identifier_candidates"
			}
			cut(reason)
			r.status.Status = "partial"
			r.status.Detail = "candidate_limit"
		}
	}
	ownertrace.From(ctx).Stage("filter")
	priorityKey := ""
	if strategy == model.StrategyDenseIdentifierPriorityV1 && len(identifierHits) > 0 && (vec.status.Status == "ok" || vec.status.Status == "partial") {
		priority, proofErr := e.identifierPriority(ctx, auth, identifiers, identifierHits, pool, lex.projector.profile.Params.MaxChunkBytes)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if proofErr != nil {
			lex.status.Status, lex.status.Detail = "failed", "identifier_verification_failed"
		} else if priority != nil {
			priorityKey = priority.key
			if pool[priorityKey] == nil {
				pool[priorityKey] = priority
			}
			pool[priorityKey].routes = append(pool[priorityKey].routes, "lexical")
		}
	}
	ordered := make([]*candidate, 0, len(pool))
	for _, c := range pool {
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].key == priorityKey || ordered[j].key == priorityKey {
			return ordered[i].key == priorityKey && ordered[j].key != priorityKey
		}
		if ordered[i].score != ordered[j].score {
			return ordered[i].score > ordered[j].score
		}
		return ordered[i].key < ordered[j].key
	})
	if len(ordered) > candidateLimit {
		ordered = ordered[:candidateLimit]
		cut("fusion_candidates")
	}
	spans := make([]model.SpanRef, len(ordered))
	for i, c := range ordered {
		spans[i] = c.span
	}
	allowed, err := e.store.FilterCurrent(ctx, auth, req.SpaceID, spans)
	if err != nil {
		return out, err
	}
	if len(allowed) != len(spans) {
		return out, fmt.Errorf("invalid output filter: %w", model.ErrInvalid)
	}
	for i, c := range ordered {
		if !allowed[i] {
			continue
		}
		if len(out.Hits) == req.MaxItems {
			cut("items")
			break
		}
		hit := model.EvidenceHit{Spans: []model.SpanRef{c.span}, Routes: c.routes, Rank: len(out.Hits) + 1}
		encoded, _ := json.Marshal(hit)
		if out.Limits.TokensEmitted+len(encoded) > req.MaxTokens {
			cut("tokens")
			break // Preserve the ranked prefix; do not prefer smaller lower ranks.
		}
		out.Hits = append(out.Hits, hit)
		out.Limits.TokensEmitted += len(encoded)
	}
	afterCorpus, afterControl, err := e.store.Watermarks(ctx, auth, req.SpaceID)
	if err != nil {
		return out, err
	}
	lag := false
	for _, r := range []*route{&lex, &vec} {
		if r.gen != nil && (r.gen.CorpusWatermark != afterCorpus || r.gen.ControlWatermark != afterControl) {
			lag = true
			if r.status.Status == "ok" {
				r.status.Status = "lagging"
				r.status.Detail = "index_watermark_lag"
			}
		}
	}
	if beforeCorpus != afterCorpus || beforeControl != afterControl {
		lag = true
		if strategy == model.StrategyHybridRRFV1 {
			exactStatus.Status = "partial"
			exactStatus.Detail = "source_changed_during_search"
		}
	}
	out.Coverage.Routes = []model.RouteStatus{exactStatus, lex.status, vec.status}
	ranking := "RRF fusion policy version 1 (k=60)."
	if strategy == model.StrategyDenseOnlyV1 {
		ranking = "Dense-only v1 preserves vector rank; exact and lexical routes are disabled, with no fallback."
	} else if strategy == model.StrategyDenseIdentifierPriorityV1 {
		ranking = "Dense identifier-priority v1: at most one span with all pinned query identifier tokens precedes dense rank; at most 20 lexical candidates and OpenSpan checks. Numeric tokens qualify; token conjunction does not imply whole-compound identity. No vector fallback."
	}
	layer := model.LayerCoverage{Layer: "evidence", Status: "current", Unit: "eligible_text_parts", Limitations: []string{"Token budget counts UTF-8 bytes of serialized hit objects, excluding the envelope.", "Exact route addresses whole text parts; indexed routes address chunks.", "No continuation in M0b; candidate work is bounded.", ranking}}
	if lag {
		layer.Status = "lagging"
	} // no invented pending count
	out.Coverage.Layers = append(out.Coverage.Layers, layer)
	snapshot, _ := json.Marshal(struct {
		Space, Lexical, Vector string
		Corpus, Control        int64
		Strategy               model.SearchStrategy
	}{req.SpaceID, lex.status.GenerationID, vec.status.GenerationID, beforeCorpus, beforeControl, strategy})
	out.Coverage.Snapshot = hashText(string(snapshot))
	out.Limits.ItemsEmitted = len(out.Hits)
	if len(cutReasons) > 0 {
		out.Coverage.Truncated = true
		out.Coverage.TruncationReason = strings.Join(cutReasons, ",")
		out.Coverage.NoContinuation = "m0b_single_page"
	}
	out.Status = "no_matches_in_searched_slice"
	failed := exactStatus.Status == "failed" || lex.status.Status == "failed" || vec.status.Status == "failed"
	switch {
	case len(out.Hits) > 0:
		out.Status = "matches"
	case failed:
		out.Status = "route_failed"
	case strategy != model.StrategyHybridRRFV1 && vec.status.Status == "unavailable":
		out.Status = "route_unavailable"
	case len(cutReasons) > 0:
		out.Status = "budget_exhausted"
	case lag:
		out.Status = "partial_index"
	}
	return out, nil
}
