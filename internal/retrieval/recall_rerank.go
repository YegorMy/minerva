package retrieval

import (
	"context"
	"errors"
	"math"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

// sumRerankUsage preserves uncertainty separately for each measured field. It
// also refuses overflow rather than presenting a wrapped count as measured work.
func sumRerankUsage(a, b model.RerankUsage) model.RerankUsage {
	sum := func(x, y *int64) *int64 {
		if x == nil || y == nil || *x < 0 || *y < 0 || *y > math.MaxInt64-*x {
			return nil
		}
		v := *x + *y
		return &v
	}
	return model.RerankUsage{Calls: sum(a.Calls, b.Calls), TotalTokens: sum(a.TotalTokens, b.TotalTokens), InputTokens: sum(a.InputTokens, b.InputTokens)}
}

func addMemoryDrop(rc *model.RerankCoverage, drop string) {
	if drop == "status" {
		rc.DroppedStatus++
	} else {
		addDrop(rc, drop)
	}
}

func (e *Engine) recallReranked(ctx context.Context, auth model.Auth, run *recallRun) (model.RecallResult, error) {
	z := int64(0)
	rc := &model.RerankCoverage{Status: model.RerankUnavailable, Usage: model.RerankUsage{Calls: &z, TotalTokens: &z, InputTokens: &z}}
	run.out.Coverage.Rerank = rc
	run.submitted = map[string]int{}
	run.lex = route{status: model.RouteStatus{Name: "lexical", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}}
	run.vec = route{status: model.RouteStatus{Name: "vector", Status: "unavailable", Detail: "not_run"}}
	finish := func(status, detail string) (model.RecallResult, error) {
		rc.Status, rc.Detail = status, detail
		if status != model.RerankOK {
			run.out.Items = []model.RecallItem{}
			run.out.Limits.TokensEmitted = 0
		}
		return e.finishRecall(ctx, auth, run)
	}
	p := e.searchProfile
	if e.reranker == nil {
		return finish(model.RerankUnavailable, "reranker_unconfigured")
	}
	run.out.Coverage.SearchProfileID, rc.ProfileID, rc.PoolCap = p.ID, p.RerankerProfileID, p.MaxPairs*len(run.req.Queries)
	if p.CandidatePolicy != string(run.req.Strategy) || ValidateRerankBinding(e.embedder, e.reranker, p) != nil {
		return finish(model.RerankUnavailable, "reranker_binding_incompatible")
	}
	var err error
	run.vec, err = e.resolve(ctx, auth, run.req.SpaceID, model.GenerationBeliefVector, run.req.VectorGeneration)
	if err != nil {
		return run.out, err
	}
	if run.req.Strategy == model.StrategyRerankV1 {
		run.lex, err = e.resolve(ctx, auth, run.req.SpaceID, model.GenerationBeliefLexical, run.req.LexicalGeneration)
		if err != nil {
			return run.out, err
		}
	}
	for _, r := range []*route{&run.vec, &run.lex} {
		if r.status.Status == "failed" {
			return finish(model.RerankFailed, "candidate_route_failed")
		}
		if r.status.Status == "unavailable" {
			return finish(model.RerankUnavailable, "candidate_route_unavailable")
		}
	}
	fused := map[string]*memoryCandidate{}
	for _, q := range run.req.Queries {
		pool := map[string]*memoryCandidate{}
		for _, r := range []*route{&run.vec, &run.lex} {
			if r.status.Status == model.RouteStatusDisabled {
				continue
			}
			var page model.QueryPage
			var queryErr error
			k := p.DenseTopK
			if r == &run.vec {
				var vectors [][]float32
				vectors, queryErr = e.embedded(ctx, r.embedding, embed.KindQuery, []string{q})
				if queryErr == nil {
					page, queryErr = e.store.QueryVectors(ctx, auth, run.req.SpaceID, r.gen.ID, vectors[0], k)
				}
			} else {
				k = p.LexicalTopK
				var normalized string
				normalized, queryErr = r.projector.Normalize(q)
				if queryErr == nil && normalized != "" {
					page, queryErr = e.store.QueryLexical(ctx, auth, run.req.SpaceID, r.gen.ID, normalized, k)
				} else if queryErr == nil {
					page.Exhausted = true
				}
			}
			if ctx.Err() != nil {
				return run.out, ctx.Err()
			}
			if errors.Is(queryErr, model.ErrDenied) {
				return run.out, model.ErrDenied
			}
			if queryErr == nil && (len(page.Hits) > k || page.Examined < 0) {
				queryErr = model.ErrInvalid
			}
			if queryErr == nil {
				queryErr = addMemoryHits(pool, page.Hits, r.status.Name)
			}
			if queryErr != nil || len(pool) > p.MaxPairs {
				r.status.Status, r.status.Detail = "failed", "route_failed"
				return finish(model.RerankFailed, "candidate_route_failed")
			}
			if !page.Exhausted {
				r.status.Status, r.status.Detail = "partial", "candidate_limit"
				run.cut(r.status.Name + "_candidates")
			}
			if page.Examined > len(page.Hits) {
				run.cut("protected_or_unverified_candidates")
			}
		}
		rc.CandidatesPooled += len(pool)
		ordered := memoryOrder(pool, false)
		eligible := make([]*memoryCandidate, 0, len(ordered))
		docs := make([]string, 0, len(ordered))
		refs := make([]model.MemoryRef, 0, len(ordered))
		for _, c := range ordered {
			it, drop, err := e.canonicalMemory(ctx, auth, run.req, c)
			if ctx.Err() != nil {
				return run.out, ctx.Err()
			}
			if err != nil {
				return finish(model.RerankFailed, "canonical_read_failed")
			}
			if drop != "" {
				addMemoryDrop(rc, drop)
				run.cutDrop(drop)
				continue
			}
			eligible = append(eligible, c)
			docs = append(docs, it.Text)
			refs = append(refs, c.ref)
		}
		checks, err := e.checkMemories(ctx, auth, run.req.SpaceID, refs)
		if err != nil {
			return run.out, err
		}
		n := 0
		for i, check := range checks {
			if drop := memoryCheckDrop(check); drop != "" {
				addMemoryDrop(rc, drop)
				run.cutDrop(drop)
				continue
			}
			eligible[n], docs[n], refs[n] = eligible[i], docs[i], refs[i]
			n++
		}
		eligible, docs, refs = eligible[:n], docs[:n], refs[:n]
		if n == 0 {
			continue
		}
		if ValidateRerankBinding(e.embedder, e.reranker, p) != nil {
			return finish(model.RerankUnavailable, "reranker_binding_changed")
		}
		if ctx.Err() != nil {
			return run.out, ctx.Err()
		}
		rc.CandidatesSubmitted += n
		for _, ref := range refs {
			run.submitted[memoryKey(ref)]++
		}
		scores, usage, callErr := e.reranker.Rerank(ctx, q, docs)
		if usage.Validate() != nil {
			usage = model.RerankUsage{}
			callErr = model.ErrInvalid
		}
		rc.Usage = sumRerankUsage(rc.Usage, usage)
		if ctx.Err() != nil {
			return run.out, ctx.Err()
		}
		if callErr != nil {
			return finish(model.RerankFailed, "reranker_failed")
		}
		if rerank.ValidateScores(n, scores) != nil {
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
		// Raw scores never cross a query boundary, including single-candidate calls.
		for rank, i := range order {
			c := eligible[i]
			target := fused[c.key]
			if target == nil {
				target = &memoryCandidate{ref: c.ref, key: c.key}
				fused[c.key] = target
			}
			target.score += 1 / (60 + float64(rank+1))
			target.routes = uniqueStrings(append(target.routes, c.routes...))
		}
	}
	if err := e.emitRecall(ctx, auth, run, fused); err != nil {
		return run.out, err
	}
	return finish(model.RerankOK, "")
}
