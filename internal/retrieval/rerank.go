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
	"github.com/YegorMy/minerva/rerank"
	"github.com/YegorMy/minerva/storage"
)

// ValidateRerankBinding checks the complete adapter pair before opening storage.
// It does not call either provider. Rechecked at search time because adapters
// supplied by a host may change their profiles.
func ValidateRerankBinding(em embed.Embedder, rr rerank.Reranker, p model.SearchProfile) error {
	if rr == nil {
		return fmt.Errorf("reranker is required: %w", model.ErrInvalid)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	ep, err := embeddingProfile(em)
	if err != nil {
		return fmt.Errorf("rerank requires an embedding profile: %w", model.ErrInvalid)
	}
	rp := rr.Profile()
	if err := rp.Validate(); err != nil {
		return err
	}
	if p.RerankerProfileID != model.RerankerProfileID(rp) || p.EmbeddingProfileID != ep.ID {
		return fmt.Errorf("rerank binding profile mismatch: %w", model.ErrInvalid)
	}
	return nil
}

// NewWithReranker constructs an engine with one immutable search-profile binding.
// observe receives a fresh slice of the exact eligible spans submitted to the
// adapter, including failed calls. It receives no text and must be concurrency
// safe; it must not call back into the service. This is an optional eval hook.
func NewWithReranker(store storage.IndexStore, reader EvidenceReader, em embed.Embedder, rr rerank.Reranker, p model.SearchProfile, observe func([]model.SpanRef)) (*Engine, error) {
	if err := ValidateRerankBinding(em, rr, p); err != nil {
		return nil, err
	}
	p.ID = model.SearchProfileID(p)
	e := New(store, reader, em)
	e.reranker, e.searchProfile, e.observeCandidates = rr, p, observe
	return e, nil
}

// canonicalCandidate reads only through the public, policy-gated reader. The
// current event is checked before opening the immutable span; projection text
// and metadata are never forwarded to a model.
func (e *Engine) canonicalCandidate(ctx context.Context, auth model.Auth, space string, span model.SpanRef) (string, string, error) {
	event, err := e.reader.OpenSource(ctx, auth, model.SourceRef{EventID: span.EventID})
	if err != nil {
		return "", candidateDrop(err), err
	}
	if event.ID != span.EventID || event.Revision != span.Revision {
		return "", "stale", nil
	}
	conv, err := e.reader.OpenConversation(ctx, auth, event.ConversationID)
	if err != nil {
		return "", candidateDrop(err), err
	}
	if conv.SpaceID != space {
		return "", "", model.ErrInvalid
	}
	text, err := span.Extract(event.Parts)
	if err != nil || !utf8.ValidString(text) {
		return "", "stale", nil
	}
	quote, err := e.reader.OpenSpan(ctx, auth, span)
	if err != nil {
		return "", candidateDrop(err), err
	}
	if quote.Text != text {
		return "", "", model.ErrInvalid
	}
	return text, "", nil
}

func candidateDrop(err error) string {
	switch {
	case errors.Is(err, model.ErrDenied):
		return "denied"
	case errors.Is(err, model.ErrDeleted):
		return "deleted"
	case errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrConflict):
		return "stale"
	}
	return ""
}

func addDrop(c *model.RerankCoverage, reason string) {
	switch reason {
	case "denied":
		c.DroppedDenied++
	case "deleted":
		c.DroppedDeleted++
	default:
		c.DroppedStale++
	}
}

func (e *Engine) lexicalCandidates(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest, k int, r route, sel *storage.AutoSelection) (model.QueryPage, error) {
	q, err := r.projector.evidenceLexicalQuery(req.Query)
	if err != nil {
		return model.QueryPage{}, err
	}
	if q == "" {
		return model.QueryPage{Exhausted: true}, nil
	}
	if sel != nil {
		return e.store.(storage.AutoQuoteStore).QueryAutoLexical(ctx, auth, req.SpaceID, r.gen.ID, q, k, sel)
	}
	if req.Scope != nil {
		return e.store.QueryScopedLexical(ctx, auth, req.SpaceID, r.gen.ID, q, k, *req.Scope)
	}
	return e.store.QueryLexical(ctx, auth, req.SpaceID, r.gen.ID, q, k)
}

func selectionFingerprint(sel *storage.AutoSelection) string {
	if sel == nil {
		return ""
	}
	return sel.Fingerprint
}

func (e *Engine) searchReranked(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest, out model.SearchEvidenceResult) (model.SearchEvidenceResult, error) {
	out.Coverage.Strategy = req.Strategy
	z := int64(0)
	rc := &model.RerankCoverage{Status: model.RerankUnavailable, Usage: model.RerankUsage{Calls: &z, TotalTokens: &z}}
	out.Coverage.Rerank = rc
	lex := route{status: model.RouteStatus{Name: "lexical", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}}
	vec := route{status: model.RouteStatus{Name: "vector", Status: "unavailable", Detail: "not_run"}}
	exact := model.RouteStatus{Name: "exact", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}
	beforeCorpus, beforeControl, err := e.store.Watermarks(ctx, auth, req.SpaceID)
	if err != nil {
		return out, err
	}
	// An automatic quote query takes its selection once, before the branches and any early finish.
	var sel *storage.AutoSelection
	if req.AutoContextID != "" {
		auto, ok := e.store.(storage.AutoQuoteStore)
		if !ok {
			return out, fmt.Errorf("automatic quote selection unsupported by this store: %w", model.ErrInvalid)
		}
		if sel, err = auto.AutoSelection(ctx, auth, req.SpaceID, req.AutoContextID); err != nil {
			return out, err
		}
	}
	cutReasons := []string{}
	outputBudgetCut := false
	finish := func(status, detail string) (model.SearchEvidenceResult, error) {
		rc.Status, rc.Detail = status, detail
		if status != model.RerankOK {
			out.Hits = []model.EvidenceHit{}
			out.Limits.TokensEmitted = 0
		}
		if ctx.Err() == nil {
			if status != model.RerankOK {
				ownertrace.From(ctx).Failed(detail)
			}
			ownertrace.From(ctx).Stage("filter")
		}
		afterCorpus, afterControl, err := e.store.Watermarks(ctx, auth, req.SpaceID)
		if err != nil {
			out.Hits = []model.EvidenceHit{}
			out.Limits.TokensEmitted = 0
			return out, err
		}
		lag := beforeCorpus != afterCorpus || beforeControl != afterControl
		for _, r := range []*route{&lex, &vec} {
			if r.gen != nil && (r.gen.CorpusWatermark != afterCorpus || r.gen.ControlWatermark != afterControl) {
				lag = true
				if r.status.Status == "ok" {
					r.status.Status, r.status.Detail = "lagging", "index_watermark_lag"
				}
			}
		}
		out.Coverage.Routes = []model.RouteStatus{exact, lex.status, vec.status}
		layer := model.LayerCoverage{Layer: "evidence", Status: "current", Unit: "eligible_text_parts", Limitations: []string{
			"Reranker scores order a bounded canonical span pool; no fallback or score threshold.",
			"Token budget counts UTF-8 bytes of serialized hit objects, excluding the envelope.",
			"Candidate limits are fixed by the search profile; no refill or continuation.",
		}}
		if lag {
			layer.Status = "lagging"
		}
		out.Coverage.Layers = append(out.Coverage.Layers, layer)
		snapshot, _ := json.Marshal(struct {
			Space, Lexical, Vector, SearchProfile string
			Corpus, Control                       int64
			Strategy                              model.SearchStrategy
			Scope                                 *model.SourceScope `json:",omitempty"`
			Selection                             string             `json:",omitempty"`
		}{req.SpaceID, lex.status.GenerationID, vec.status.GenerationID, out.Coverage.SearchProfileID, beforeCorpus, beforeControl, req.Strategy, req.Scope, selectionFingerprint(sel)})
		out.Coverage.Snapshot = hashText(string(snapshot))
		out.Limits.ItemsEmitted = len(out.Hits)
		if len(cutReasons) > 0 {
			out.Coverage.Truncated = true
			out.Coverage.TruncationReason = strings.Join(cutReasons, ",")
			out.Coverage.NoContinuation = "m0b_single_page"
		}
		switch {
		case status == model.RerankFailed:
			out.Status = "route_failed"
		case status == model.RerankUnavailable:
			out.Status = "route_unavailable"
		case len(out.Hits) > 0:
			out.Status = "matches"
		case outputBudgetCut:
			out.Status = "budget_exhausted"
		case lag:
			out.Status = "partial_index"
		default:
			out.Status = "no_matches_in_searched_slice"
		}
		return out, nil
	}
	p := e.searchProfile
	if e.reranker == nil {
		return finish(model.RerankUnavailable, "reranker_unconfigured")
	}
	// The configured binding is immutable; a request may not silently run its
	// other candidate policy under the same search-profile ID.
	out.Coverage.SearchProfileID, rc.ProfileID, rc.PoolCap = p.ID, p.RerankerProfileID, p.MaxPairs
	if p.CandidatePolicy != string(req.Strategy) || ValidateRerankBinding(e.embedder, e.reranker, p) != nil {
		return finish(model.RerankUnavailable, "reranker_binding_incompatible")
	}
	vec, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationVector, req.VectorGeneration)
	if err != nil {
		return out, err
	}
	if req.Strategy == model.StrategyRerankV1 {
		lex, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationLexical, req.LexicalGeneration)
		if err != nil {
			return out, err
		}
	}
	for _, r := range []*route{&vec, &lex} {
		if r.status.Status == "failed" {
			return finish(model.RerankFailed, "candidate_route_failed")
		}
		if r.status.Status == "unavailable" {
			return finish(model.RerankUnavailable, "candidate_route_unavailable")
		}
	}
	pool := map[string]*candidate{}
	// Lexical candidates do not depend on the query vector, so the hybrid
	// strategy reads them while the vector branch embeds and scans. The result
	// is held until the vector branch is merged, keeping the pool order fixed.
	var lexPage model.QueryPage
	var lexErr error
	lexDone := make(chan struct{})
	lexCtx, stopLex := context.WithCancel(ctx)
	defer func() {
		stopLex()
		<-lexDone
	}()
	if lex.status.Status == model.RouteStatusDisabled {
		close(lexDone)
	} else {
		go func(lex route) {
			defer close(lexDone)
			defer ownertrace.From(ctx).Branch("lexical")()
			lexPage, lexErr = e.lexicalCandidates(lexCtx, auth, req, p.LexicalTopK, lex, sel)
		}(lex)
	}
	for _, r := range []*route{&vec, &lex} {
		if r.status.Status == model.RouteStatusDisabled {
			continue
		}
		var page model.QueryPage
		var queryErr error
		k := p.DenseTopK
		if r == &vec {
			var v [][]float32
			ownertrace.From(ctx).Stage("query_embed")
			v, queryErr = e.embedded(ctx, r.embedding, embed.KindQuery, []string{req.Query})
			if queryErr == nil {
				ownertrace.From(ctx).Stage("dense")
				if sel != nil {
					page, queryErr = e.store.(storage.AutoQuoteStore).QueryAutoVectors(ctx, auth, req.SpaceID, r.gen.ID, v[0], k, sel)
				} else if req.Scope != nil {
					page, queryErr = e.store.QueryScopedVectors(ctx, auth, req.SpaceID, r.gen.ID, v[0], k, *req.Scope)
				} else {
					page, queryErr = e.store.QueryVectors(ctx, auth, req.SpaceID, r.gen.ID, v[0], k)
				}
			}
		} else {
			k = p.LexicalTopK
			ownertrace.From(ctx).Stage("lexical_wait")
			<-lexDone
			page, queryErr = lexPage, lexErr
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(queryErr, model.ErrDenied) {
			return out, model.ErrDenied
		}
		if queryErr == nil && len(page.Hits) > k {
			queryErr = model.ErrInvalid
		}
		if queryErr == nil {
			queryErr = addCandidates(pool, page.Hits, r.status.Name)
		}
		if queryErr != nil || len(pool) > p.MaxPairs {
			r.status.Status, r.status.Detail = "failed", "route_failed"
			return finish(model.RerankFailed, "candidate_route_failed")
		}
		if !page.Exhausted {
			r.status.Status, r.status.Detail = "partial", "candidate_limit"
			cutReasons = append(cutReasons, r.status.Name+"_candidates")
		}
	}
	ownertrace.From(ctx).Stage("filter")
	rc.CandidatesPooled = len(pool)
	ordered := make([]*candidate, 0, len(pool))
	for _, c := range pool {
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].key < ordered[j].key })
	eligible := make([]*candidate, 0, len(ordered))
	docs := make([]string, 0, len(ordered))
	spans := make([]model.SpanRef, 0, len(ordered))
	for _, c := range ordered {
		text, drop, readErr := e.canonicalCandidate(ctx, auth, req.SpaceID, c.span)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if drop != "" {
			addDrop(rc, drop)
			continue
		}
		if readErr != nil {
			return finish(model.RerankFailed, "canonical_read_failed")
		}
		eligible = append(eligible, c)
		docs = append(docs, text)
		spans = append(spans, c.span)
	}
	// Close the preparation window: readers above can race with source revision,
	// deletion or a host policy change. Never send a stale prepared quote.
	allowed, err := e.store.FilterCurrent(ctx, auth, req.SpaceID, spans)
	if err != nil {
		return out, err
	}
	if len(allowed) != len(spans) {
		return finish(model.RerankFailed, "current_filter_invalid")
	}
	n := 0
	for i, yes := range allowed {
		if !yes {
			// Public reads can distinguish a current denial/deletion. Otherwise
			// the prepared span was invalidated; do not try to resurrect it.
			_, readErr := e.reader.OpenSource(ctx, auth, model.SourceRef{EventID: spans[i].EventID})
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			drop := candidateDrop(readErr)
			if readErr != nil && drop == "" {
				return finish(model.RerankFailed, "canonical_recheck_failed")
			}
			addDrop(rc, drop)
			continue
		}
		eligible[n], docs[n], spans[n] = eligible[i], docs[i], spans[i]
		n++
	}
	eligible, docs, spans = eligible[:n], docs[:n], spans[:n]
	if n == 0 {
		return finish(model.RerankOK, "")
	}
	if ValidateRerankBinding(e.embedder, e.reranker, p) != nil {
		return finish(model.RerankUnavailable, "reranker_binding_changed")
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	rc.CandidatesSubmitted = n
	ownertrace.From(ctx).Stage("rerank")
	scores, usage, callErr := e.reranker.Rerank(ctx, req.Query, docs)
	ownertrace.From(ctx).Reranked(n, usage.Calls, usage.TotalTokens)
	rc.Usage = usage
	if usage.Validate() != nil {
		rc.Usage = model.RerankUsage{}
		callErr = model.ErrInvalid
	}
	if e.observeCandidates != nil {
		e.observeCandidates(append([]model.SpanRef(nil), spans...))
	}
	if ctx.Err() != nil {
		rc.Status, rc.Detail = model.RerankFailed, "cancelled"
		return out, ctx.Err()
	}
	// finish closes the rerank stage itself, so a failed call is attributed to it.
	if callErr != nil {
		return finish(model.RerankFailed, "reranker_failed")
	}
	ownertrace.From(ctx).Stage("filter")
	if err := rerank.ValidateScores(n, scores); err != nil {
		return finish(model.RerankFailed, "reranker_invalid_scores")
	}
	if ValidateRerankBinding(e.embedder, e.reranker, p) != nil {
		return finish(model.RerankFailed, "reranker_binding_changed")
	}
	if e.reranker.Profile().ScoreConvention == model.ScoreProbability {
		for _, s := range scores {
			if s < 0 || s > 1 {
				return finish(model.RerankFailed, "reranker_invalid_scores")
			}
		}
	}
	keys := make([]string, n)
	for i, c := range eligible {
		keys[i] = c.key
	}
	order, err := rerank.Order(scores, keys)
	if err != nil {
		return finish(model.RerankFailed, "reranker_invalid_scores")
	}
	allowed, err = e.store.FilterCurrent(ctx, auth, req.SpaceID, spans)
	if err != nil {
		return out, err
	}
	if len(allowed) != n {
		return finish(model.RerankFailed, "current_filter_invalid")
	}
	for _, yes := range allowed {
		if !yes {
			rc.PostFiltered++
		}
	}
	for _, i := range order {
		if !allowed[i] {
			continue
		}
		if len(out.Hits) == req.MaxItems {
			cutReasons = append(cutReasons, "items")
			outputBudgetCut = true
			break
		}
		c := eligible[i]
		hit := model.EvidenceHit{Score: &scores[i], Spans: []model.SpanRef{c.span}, Routes: c.routes, Rank: len(out.Hits) + 1}
		b, _ := json.Marshal(hit)
		if len(b) > req.MaxTokens-out.Limits.TokensEmitted {
			cutReasons = append(cutReasons, "tokens")
			outputBudgetCut = true
			break
		}
		out.Hits = append(out.Hits, hit)
		out.Limits.TokensEmitted += len(b)
	}
	return finish(model.RerankOK, "")
}
