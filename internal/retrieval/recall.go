package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type memoryCandidate struct {
	ref    model.MemoryRef
	key    string
	score  float64
	routes []string
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	for _, v := range values {
		seen[strings.TrimSpace(v)] = true
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func memoryKey(ref model.MemoryRef) string { b, _ := json.Marshal(ref); return string(b) }

func addMemoryHits(pool map[string]*memoryCandidate, hits []model.DocHit, name string) error {
	for _, h := range hits {
		if h.Memory == nil || h.Memory.Kind != model.RefBelief || h.Memory.Validate() != nil || len(h.Spans) != 0 || h.Rank <= 0 {
			return model.ErrInvalid
		}
	}
	seen := map[string]bool{}
	for _, h := range hits {
		key := memoryKey(*h.Memory)
		if seen[key] {
			continue
		}
		seen[key] = true
		c := pool[key]
		if c == nil {
			c = &memoryCandidate{ref: *h.Memory, key: key, routes: []string{name}}
			pool[key] = c
		}
		c.routes = uniqueStrings(append(c.routes, name))
		c.score += 1 / (60 + float64(h.Rank))
	}
	return nil
}

func (e *Engine) recallRoute(ctx context.Context, auth model.Auth, req model.RecallRequest, r *route, cut func(string)) (map[string]*memoryCandidate, error) {
	pool := map[string]*memoryCandidate{}
	if r.status.Status != "ok" {
		return pool, nil
	}
	for _, q := range req.Queries {
		var page model.QueryPage
		var err error
		if r.status.Name == "lexical" {
			var normalized string
			normalized, err = r.projector.Normalize(q)
			if err == nil && normalized != "" {
				page, err = e.store.QueryLexical(ctx, auth, req.SpaceID, r.gen.ID, normalized, candidateLimit)
			} else if err == nil {
				page.Exhausted = true
			}
		} else {
			var vectors [][]float32
			vectors, err = e.embedded(ctx, r.embedding, embed.KindQuery, []string{q})
			if err == nil {
				page, err = e.store.QueryVectors(ctx, auth, req.SpaceID, r.gen.ID, vectors[0], candidateLimit)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, model.ErrDenied) {
			return nil, model.ErrDenied
		}
		if err == nil && (len(page.Hits) > candidateLimit || page.Examined < 0) {
			err = model.ErrInvalid
		}
		if err == nil {
			err = addMemoryHits(pool, page.Hits, r.status.Name)
		}
		if err != nil {
			r.status.Status, r.status.Detail = "failed", "route_failed"
			return map[string]*memoryCandidate{}, nil
		}
		if !page.Exhausted {
			cut(r.status.Name + "_candidates")
			r.status.Status, r.status.Detail = "partial", "candidate_limit"
		}
		if page.Examined > len(page.Hits) {
			cut("protected_or_unverified_candidates")
		}
	}
	return pool, nil
}

// Recall returns whole canonical current beliefs. Ranking is over immutable index
// targets; authorization, root protection, freshness and metadata come from canonical
// reads. All queries share one output budget; there is no evidence/source fallback.
func (e *Engine) Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (out model.RecallResult, err error) {
	out = model.RecallResult{Items: []model.RecallItem{}, Coverage: model.SearchCoverage{Routes: []model.RouteStatus{}, Layers: []model.LayerCoverage{}}}
	defer func() {
		if err != nil {
			out.Items = []model.RecallItem{}
			out.Limits.ItemsEmitted = 0
			out.Limits.TokensEmitted = 0
			if out.Coverage.Rerank != nil {
				out.Coverage.Rerank.Status, out.Coverage.Rerank.Detail = model.RerankFailed, "request_failed"
			}
		}
	}()
	if err = ctx.Err(); err != nil {
		return out, err
	}
	if err = req.Validate(); err != nil {
		return out, err
	}
	if err = policy.Check(auth, req.SpaceID, false); err != nil {
		return out, err
	}
	if e.store == nil || e.beliefSource == nil || e.beliefReader == nil {
		return out, fmt.Errorf("belief retrieval unavailable: %w", model.ErrInvalid)
	}
	strategy, err := model.EffectiveStrategy(req.Strategy)
	if err != nil {
		return out, err
	}
	switch strategy {
	case model.StrategyAutoV1, model.StrategyDenseOnlyV1, model.StrategyHybridRRFV1, model.StrategyRerankV1, model.StrategyDenseRerankV1:
	default:
		return out, fmt.Errorf("recall strategy unsupported: %w", model.ErrInvalid)
	}
	req = req.Normalize()
	req.Queries = uniqueStrings(req.Queries)
	req.Statuses = uniqueStrings(req.Statuses)
	req.Mode = "current"
	req.Kinds = []string{model.RecallKindBelief}
	out.Limits = model.AppliedLimits{MaxItems: req.MaxItems, MaxTokens: req.MaxTokens, Tokenizer: model.RecallBudgetUnit}
	beforeMemory, beforeControl, err := e.beliefSource.MemoryWatermarks(ctx, auth, req.SpaceID)
	if err != nil {
		return out, err
	}
	run := recallRun{req: req, out: out, beforeMemory: beforeMemory, beforeControl: beforeControl}
	if strategy == model.StrategyRerankV1 || strategy == model.StrategyDenseRerankV1 {
		run.req.Strategy, run.out.Coverage.Strategy = strategy, strategy
		return e.recallReranked(ctx, auth, &run)
	}
	run.vec, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationBeliefVector, req.VectorGeneration)
	if err != nil {
		return run.out, err
	}
	if strategy == model.StrategyAutoV1 {
		strategy = model.StrategyDenseOnlyV1
		if req.VectorGeneration == "" && run.vec.status.Status == "unavailable" && run.vec.status.Detail == "no_generation" {
			strategy = model.StrategyHybridRRFV1
		}
	}
	run.req.Strategy, run.out.Coverage.Strategy = strategy, strategy
	run.lex = route{status: model.RouteStatus{Name: "lexical", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}}
	if strategy == model.StrategyHybridRRFV1 {
		run.lex, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationBeliefLexical, req.LexicalGeneration)
		if err != nil {
			return run.out, err
		}
	}
	pool := map[string]*memoryCandidate{}
	for _, r := range []*route{&run.lex, &run.vec} {
		local, routeErr := e.recallRoute(ctx, auth, run.req, r, run.cut)
		if routeErr != nil {
			return run.out, routeErr
		}
		for key, c := range local {
			if old := pool[key]; old != nil {
				old.score += c.score
				old.routes = append(old.routes, r.status.Name)
			} else {
				pool[key] = c
			}
		}
	}
	if err := e.emitRecall(ctx, auth, &run, pool); err != nil {
		return run.out, err
	}
	return e.finishRecall(ctx, auth, &run)
}
