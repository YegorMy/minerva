package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"aluna/minerva/embed"
	"aluna/minerva/model"
	"aluna/minerva/policy"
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
	if strategy != model.StrategyAutoV1 && strategy != model.StrategyDenseOnlyV1 && strategy != model.StrategyHybridRRFV1 {
		return out, fmt.Errorf("recall strategy unsupported in M1a.2: %w", model.ErrInvalid)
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
	vec, err := e.resolve(ctx, auth, req.SpaceID, model.GenerationBeliefVector, req.VectorGeneration)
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
	req.Strategy = strategy
	lex := route{status: model.RouteStatus{Name: "lexical", Status: model.RouteStatusDisabled, Detail: model.RouteDetailNotSelected}}
	if strategy == model.StrategyHybridRRFV1 {
		lex, err = e.resolve(ctx, auth, req.SpaceID, model.GenerationBeliefLexical, req.LexicalGeneration)
		if err != nil {
			return out, err
		}
	}
	var cuts []string
	cut := func(reason string) {
		for _, r := range cuts {
			if r == reason {
				return
			}
		}
		cuts = append(cuts, reason)
	}
	pool := map[string]*memoryCandidate{}
	for _, r := range []*route{&lex, &vec} {
		local, routeErr := e.recallRoute(ctx, auth, req, r, cut)
		if routeErr != nil {
			return out, routeErr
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
	ordered := make([]*memoryCandidate, 0, len(pool))
	for _, c := range pool {
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].score != ordered[j].score {
			return ordered[i].score > ordered[j].score
		}
		return ordered[i].key < ordered[j].key
	})
	if len(ordered) > candidateLimit {
		ordered = ordered[:candidateLimit]
		cut("fusion_candidates")
	}
	statuses := map[string]bool{}
	for _, s := range req.Statuses {
		statuses[s] = true
	}
	prepared := make([]model.RecallItem, 0, len(ordered))
	for _, c := range ordered {
		v, readErr := e.beliefReader.OpenMemory(ctx, auth, c.ref)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(readErr, model.ErrDenied) || errors.Is(readErr, model.ErrDeleted) || errors.Is(readErr, model.ErrNotFound) {
			cut("protected_candidates")
			continue
		}
		if readErr != nil {
			return out, errors.New("canonical belief read failed")
		}
		if v.Freshness != model.FreshnessCurrent || v.Head != c.ref.Revision {
			cut("freshness_" + string(v.Freshness))
			continue
		}
		b := v.Belief
		if b == nil || b.ID != c.ref.ID || b.Revision != c.ref.Revision || b.SpaceID != req.SpaceID {
			return out, fmt.Errorf("canonical belief identity mismatch: %w", model.ErrInvalid)
		}
		if !statuses[b.Status] {
			continue
		}
		prepared = append(prepared, model.RecallItem{Ref: c.ref, Kind: model.RecallKindBelief, Text: b.Statement, Resolution: "full", HomeContexts: b.HomeContexts, DistanceReason: "position_unknown", Status: b.Status, Basis: b.Basis, Attribution: b.Attribution, RecordKind: b.RecordKind, Scope: b.Scope, ValidFrom: b.ValidFrom, ValidUntil: b.ValidUntil, OccurredAt: b.OccurredAt, Freshness: v.Freshness, Routes: c.routes, CanDrillDown: v.CanDrillDown, Corrections: v.Corrections})
	}
	refs := make([]model.MemoryRef, len(prepared))
	for i, it := range prepared {
		refs[i] = it.Ref
	}
	checks, err := e.beliefSource.FilterCurrentMemory(ctx, auth, req.SpaceID, refs)
	if err != nil {
		return out, err
	}
	if len(checks) != len(refs) {
		return out, fmt.Errorf("invalid memory filter size: %w", model.ErrInvalid)
	}
	for i, it := range prepared {
		check := checks[i]
		if check.Ref != it.Ref {
			return out, fmt.Errorf("invalid memory filter identity: %w", model.ErrInvalid)
		}
		if check.Freshness != model.FreshnessCurrent || check.Head != it.Ref.Revision {
			cut("freshness_" + string(check.Freshness))
			continue
		}
		if len(out.Items) == req.MaxItems {
			cut("items")
			break
		}
		encoded, encodeErr := json.Marshal(it)
		if encodeErr != nil {
			return out, model.ErrInvalid
		}
		if out.Limits.TokensEmitted+len(encoded) > req.MaxTokens {
			cut("tokens")
			break
		}
		out.Items = append(out.Items, it)
		out.Limits.TokensEmitted += len(encoded)
	}
	afterMemory, afterControl, err := e.beliefSource.MemoryWatermarks(ctx, auth, req.SpaceID)
	if err != nil {
		return out, err
	}
	changed := beforeMemory != afterMemory || beforeControl != afterControl
	lag := changed
	if changed {
		// Bounded single pass: a moving canonical snapshot is not a current-text guarantee.
		out.Items = []model.RecallItem{}
		out.Limits.TokensEmitted = 0
		cut("memory_changed_during_recall")
	}
	available, failed := false, false
	for _, r := range []*route{&lex, &vec} {
		failed = failed || r.status.Status == "failed"
		available = available || r.status.Status == "ok" || r.status.Status == "partial"
		if r.gen != nil && (r.gen.MemoryWatermark != afterMemory || r.gen.ControlWatermark != afterControl) {
			lag = true
			if r.status.Status == "ok" {
				r.status.Status, r.status.Detail = "lagging", "index_watermark_lag"
			}
		}
	}
	out.Coverage.Routes = []model.RouteStatus{lex.status, vec.status}
	layer := model.LayerCoverage{Layer: "belief", Status: "current", Unit: "eligible_belief_heads", Limitations: []string{
		"Whole canonical Statements of current heads only; status and validity dates remain explicit.",
		"RRF k=60 over selected belief routes and unique normalized queries; one shared serialized-item UTF-8 byte budget.",
		"At most 512 candidates per route/query and after fusion; no refill or continuation in M1a.2.",
		"Unknown pending count; source exact, rerank and identifier-priority are not Recall routes in M1a.2.",
	}}
	if lag {
		layer.Status = "lagging"
	} else if failed || !available || len(cuts) > 0 {
		layer.Status = "partial"
	}
	out.Coverage.Layers = []model.LayerCoverage{layer}
	snapshot, _ := json.Marshal(struct {
		Principal                                    string
		Request                                      model.RecallRequest
		Routes                                       []model.RouteStatus
		BeforeMemory, BeforeControl, Memory, Control int64
	}{auth.Principal, req, out.Coverage.Routes, beforeMemory, beforeControl, afterMemory, afterControl})
	out.Coverage.Snapshot = hashText(string(snapshot))
	out.Limits.ItemsEmitted = len(out.Items)
	if len(cuts) > 0 {
		out.Coverage.Truncated = true
		out.Coverage.TruncationReason = strings.Join(cuts, ",")
		out.Coverage.NoContinuation = "m1a_single_page"
	}
	out.Status = "no_matches_in_searched_slice"
	switch {
	case len(out.Items) > 0:
		out.Status = "matches"
	case failed:
		out.Status = "route_failed"
	case !available:
		out.Status = "route_unavailable"
	case lag:
		out.Status = "partial_index"
	case len(cuts) > 0:
		out.Status = "budget_exhausted"
	}
	return out, nil
}
