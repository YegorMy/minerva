package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
)

// recallRun carries the bounded request's coverage and final output. The plain and
// reranked paths share the same canonical reads, output filter and byte budget.
type recallRun struct {
	req                         model.RecallRequest
	out                         model.RecallResult
	beforeMemory, beforeControl int64
	lex, vec                    route
	cuts                        []string
	// Counts submitted (query, ref) pairs, used only by the reranked path.
	submitted map[string]int
}

func (r *recallRun) cut(reason string) {
	for _, old := range r.cuts {
		if old == reason {
			return
		}
	}
	r.cuts = append(r.cuts, reason)
}

func memoryOrder(pool map[string]*memoryCandidate, byScore bool) []*memoryCandidate {
	ordered := make([]*memoryCandidate, 0, len(pool))
	for _, c := range pool {
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if byScore && ordered[i].score != ordered[j].score {
			return ordered[i].score > ordered[j].score
		}
		return ordered[i].key < ordered[j].key
	})
	return ordered
}

// canonicalMemory never uses projection text or metadata. A non-empty drop is a
// bounded category; errors from readers must not echo their input to the caller.
func (e *Engine) canonicalMemory(ctx context.Context, auth model.Auth, req model.RecallRequest, c *memoryCandidate) (model.RecallItem, string, error) {
	var item model.RecallItem
	v, err := e.beliefReader.OpenMemory(ctx, auth, c.ref)
	if ctx.Err() != nil {
		return item, "", ctx.Err()
	}
	if drop := candidateDrop(err); drop != "" {
		return item, drop, nil
	}
	if err != nil {
		return item, "", errors.New("canonical belief read failed")
	}
	if v.Freshness != model.FreshnessCurrent || v.Head != c.ref.Revision {
		switch v.Freshness {
		case model.FreshnessUnverified:
			return item, "unverified", nil
		case model.FreshnessUnavailable:
			return item, "unavailable", nil
		default:
			return item, "stale", nil
		}
	}
	b := v.Belief
	if b == nil || b.ID != c.ref.ID || b.Revision != c.ref.Revision || b.SpaceID != req.SpaceID || !utf8.ValidString(b.Statement) || b.Statement == "" {
		return item, "", fmt.Errorf("canonical belief identity or text invalid: %w", model.ErrInvalid)
	}
	allowedStatus := false
	for _, s := range req.Statuses {
		allowedStatus = allowedStatus || s == b.Status
	}
	if !allowedStatus {
		return item, "status", nil
	}
	return model.RecallItem{Ref: c.ref, Kind: model.RecallKindBelief, Text: b.Statement, Resolution: "full", HomeContexts: b.HomeContexts, DistanceReason: "position_unknown", Status: b.Status, Basis: b.Basis, Attribution: b.Attribution, RecordKind: b.RecordKind, Scope: b.Scope, ValidFrom: b.ValidFrom, ValidUntil: b.ValidUntil, OccurredAt: b.OccurredAt, ValidFromPrecision: b.ValidFromPrecision, ValidUntilPrecision: b.ValidUntilPrecision, OccurredAtPrecision: b.OccurredAtPrecision, Freshness: v.Freshness, Routes: c.routes, CanDrillDown: v.CanDrillDown, Corrections: v.Corrections}, "", nil
}

func memoryCheckDrop(check model.MemoryCheck) string {
	if check.Freshness == model.FreshnessCurrent && check.Head == check.Ref.Revision {
		return ""
	}
	if check.Reason == model.ReasonDenied {
		return "denied"
	}
	switch check.Freshness {
	case model.FreshnessUnverified:
		return "unverified"
	case model.FreshnessUnavailable:
		return "unavailable"
	default:
		return "stale"
	}
}

func (r *recallRun) cutDrop(drop string) {
	switch drop {
	case "status": // This is the requested subset, not incomplete coverage of it.
	case "denied", "deleted":
		r.cut("protected_candidates")
	default:
		r.cut("freshness_" + drop)
	}
}

func (r *recallRun) postDrop(ref model.MemoryRef, drop string) {
	r.cutDrop(drop)
	if rc := r.out.Coverage.Rerank; rc != nil {
		key := memoryKey(ref)
		rc.PostFiltered += r.submitted[key]
		delete(r.submitted, key)
	}
}

func (e *Engine) checkMemories(ctx context.Context, auth model.Auth, space string, refs []model.MemoryRef) ([]model.MemoryCheck, error) {
	checks, err := e.beliefSource.FilterCurrentMemory(ctx, auth, space, refs)
	if err != nil {
		return nil, err
	}
	if len(checks) != len(refs) {
		return nil, fmt.Errorf("invalid memory filter size: %w", model.ErrInvalid)
	}
	for i, check := range checks {
		if check.Ref != refs[i] {
			return nil, fmt.Errorf("invalid memory filter identity: %w", model.ErrInvalid)
		}
	}
	return checks, nil
}

func (e *Engine) emitRecall(ctx context.Context, auth model.Auth, r *recallRun, pool map[string]*memoryCandidate) error {
	ordered := memoryOrder(pool, true)
	if len(ordered) > candidateLimit {
		ordered = ordered[:candidateLimit]
		r.cut("fusion_candidates")
	}
	prepared := make([]model.RecallItem, 0, len(ordered))
	refs := make([]model.MemoryRef, 0, len(ordered))
	for _, c := range ordered {
		it, drop, err := e.canonicalMemory(ctx, auth, r.req, c)
		if err != nil {
			return err
		}
		if drop != "" {
			r.postDrop(c.ref, drop)
			continue
		}
		prepared = append(prepared, it)
		refs = append(refs, it.Ref)
	}
	checks, err := e.checkMemories(ctx, auth, r.req.SpaceID, refs)
	if err != nil {
		return err
	}
	for i, it := range prepared {
		if drop := memoryCheckDrop(checks[i]); drop != "" {
			r.postDrop(it.Ref, drop)
			continue
		}
		if len(r.out.Items) == r.req.MaxItems {
			r.cut("items")
			continue
		}
		encoded, err := json.Marshal(it)
		if err != nil {
			return model.ErrInvalid
		}
		if len(encoded) > r.req.MaxTokens-r.out.Limits.TokensEmitted {
			r.cut("tokens")
			continue // Whole items only, but a smaller later item may still fit.
		}
		r.out.Items = append(r.out.Items, it)
		r.out.Limits.TokensEmitted += len(encoded)
	}
	return nil
}

func (e *Engine) finishRecall(ctx context.Context, auth model.Auth, r *recallRun) (model.RecallResult, error) {
	afterMemory, afterControl, err := e.beliefSource.MemoryWatermarks(ctx, auth, r.req.SpaceID)
	if err != nil {
		return r.out, err
	}
	changed := r.beforeMemory != afterMemory || r.beforeControl != afterControl
	lag := changed
	if changed {
		r.out.Items = []model.RecallItem{}
		r.out.Limits.TokensEmitted = 0
		r.cut("memory_changed_during_recall")
		if rc := r.out.Coverage.Rerank; rc != nil && rc.Status == model.RerankOK {
			// A moving canonical snapshot invalidates all submitted pairs for this response.
			rc.PostFiltered = rc.CandidatesSubmitted
		}
	}
	available, failed := false, false
	for _, route := range []*route{&r.lex, &r.vec} {
		failed = failed || route.status.Status == "failed"
		available = available || route.status.Status == "ok" || route.status.Status == "partial"
		if route.gen != nil && (route.gen.MemoryWatermark != afterMemory || route.gen.ControlWatermark != afterControl) {
			lag = true
			if route.status.Status == "ok" {
				route.status.Status, route.status.Detail = "lagging", "index_watermark_lag"
			}
		}
	}
	r.out.Coverage.Routes = []model.RouteStatus{r.lex.status, r.vec.status}
	layer := model.LayerCoverage{Layer: "belief", Status: "current", Unit: "eligible_belief_heads", Limitations: []string{
		"Whole canonical Statements of current heads only; status and validity dates remain explicit.",
		"One shared serialized-item UTF-8 byte budget; oversized items are skipped, never clipped.",
		"At most 512 candidates after fusion; no refill or continuation. Pending count unknown.",
		"Source exact and identifier-priority are not Recall routes.",
	}}
	fusion := "belief-route-query-rrf@1"
	if rc := r.out.Coverage.Rerank; rc != nil {
		fusion = "belief-rerank-query-rrf@1"
		layer.Limitations = append(layer.Limitations,
			"Per-query pool bounded by SearchProfile; canonical current/status checks before reranking, repeated before output.",
			"Within-query reranker score order, ties by MemoryRef; across unique queries RRF k=60. No score mixing, threshold or fallback.",
			"Rerank coverage counts (query, MemoryRef) pairs; policy filters in the index have only aggregate cut coverage.")
		failed = failed || rc.Status == model.RerankFailed
		available = available && rc.Status != model.RerankUnavailable
	} else {
		layer.Limitations = append(layer.Limitations, "RRF k=60 over selected belief routes and unique queries; at most 512 candidates per route/query.")
	}
	if lag {
		layer.Status = "lagging"
	} else if failed || !available || len(r.cuts) > 0 {
		layer.Status = "partial"
	}
	r.out.Coverage.Layers = []model.LayerCoverage{layer}
	snapshot, _ := json.Marshal(struct {
		Principal                                    string
		Request                                      model.RecallRequest
		Routes                                       []model.RouteStatus
		SearchProfile, Fusion                        string
		BeforeMemory, BeforeControl, Memory, Control int64
	}{auth.Principal, r.req, r.out.Coverage.Routes, r.out.Coverage.SearchProfileID, fusion, r.beforeMemory, r.beforeControl, afterMemory, afterControl})
	r.out.Coverage.Snapshot = hashText(string(snapshot))
	r.out.Limits.ItemsEmitted = len(r.out.Items)
	partial, budget := false, false
	if len(r.cuts) > 0 {
		r.out.Coverage.Truncated = true
		r.out.Coverage.TruncationReason = strings.Join(r.cuts, ",")
		r.out.Coverage.NoContinuation = "m1a_single_page"
		for _, c := range r.cuts {
			switch c {
			case "items", "tokens":
				budget = true
			default:
				partial = true
			}
		}
	}
	r.out.Status = "no_matches_in_searched_slice"
	switch {
	case len(r.out.Items) > 0:
		r.out.Status = "matches"
	case failed:
		r.out.Status = "route_failed"
	case !available:
		r.out.Status = "route_unavailable"
	case lag || partial:
		r.out.Status = "partial_index"
	case budget:
		r.out.Status = "budget_exhausted"
	}
	return r.out, nil
}
