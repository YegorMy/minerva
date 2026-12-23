package retrieve

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/model"
)

// Service is the product API surface retrieval uses; *minerva.Service satisfies it.
type Service interface {
	store.Service
	SearchEvidence(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error)
	Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (model.RecallResult, error)
	Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error)
	OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error)
}

func fail(code ident.Code, route string) error { return &RetrievalError{Code: code, Route: route} }

func srcTime(t *time.Time) SourceTime {
	if t == nil {
		return SourceTime{}
	}
	return SourceTime{At: t, Precision: model.PrecisionInstant}
}

// Retrieve verifies the store identity, then runs the arm's fixed calls for one question: raw
// one SearchEvidence plus OpenSpan; memory one Recall; hybrid Recall, SearchEvidence and a
// bounded Evidence page for the first Recall refs. No fallback, no refill, no continuation.
// A failed, unavailable or stale route is a RetrievalError, never an empty result.
func Retrieve(ctx context.Context, svc Service, p RetrievalPolicy, b store.StoreBinding, want store.StoreIndexIdentity, k store.CellKey, q question.Question) (Candidates, error) {
	if !k.Valid() || want.Cell != k || q.Query == "" || len(q.Query) > question.MaxQueryBytes || !utf8.ValidString(q.Query) {
		return Candidates{}, fail(ident.CodeUsage, "request")
	}
	if err := store.Verify(ctx, svc, b, want); err != nil {
		return Candidates{}, fail(ident.CodeOf(err), "store")
	}
	reader := model.Auth{Principal: "g3-reader", Spaces: []string{b.SpaceID}}
	c := Candidates{Holes: want.Holes, PlanUnknown: want.PlanUnknown}
	var recalled []model.RecallItem
	if k.Arm != store.ArmRaw {
		items, route, err := recall(ctx, svc, reader, p, b, want, q)
		if err != nil {
			return Candidates{}, err
		}
		recalled = items
		c.Routes = append(c.Routes, route)
		for _, it := range items {
			c.Memory = append(c.Memory, MemoryItem{Ref: it.Ref, Text: it.Text, Status: it.Status, Basis: it.Basis, Attribution: it.Attribution, RecordKind: it.RecordKind,
				Scope: it.Scope, OccurredAt: it.OccurredAt, ValidFrom: it.ValidFrom, ValidUntil: it.ValidUntil,
				OccurredAtPrecision: it.OccurredAtPrecision, ValidFromPrecision: it.ValidFromPrecision, ValidUntilPrecision: it.ValidUntilPrecision})
		}
	}
	if k.Arm != store.ArmMemory {
		raw, route, err := search(ctx, svc, reader, p, b, want, q)
		if err != nil {
			return Candidates{}, err
		}
		c.Raw, c.Routes = raw, append(c.Routes, route)
	}
	if k.Arm == store.ArmHybrid {
		ev, route, err := evidence(ctx, svc, reader, p, recalled)
		if err != nil {
			return Candidates{}, err
		}
		c.Evidence, c.Routes = ev, append(c.Routes, route)
	}
	return c, nil
}

// routeOf classifies a search/recall result. lagging or foreign-generation routes are drift.
func routeOf(name, status string, cov model.SearchCoverage, pinned string) (RouteStatus, error) {
	switch status {
	case "route_failed", "route_unavailable":
		return RouteStatus{}, fail(ident.CodeRetrievalFailed, name)
	}
	for _, r := range cov.Routes {
		switch {
		case r.Status == "failed" || r.Status == "unavailable" && r.Name == "vector":
			return RouteStatus{}, fail(ident.CodeRetrievalFailed, name)
		case r.Status == "lagging":
			return RouteStatus{}, fail(ident.CodeIdentityDrift, name)
		case r.Name == "vector" && r.GenerationID != "" && r.GenerationID != pinned:
			return RouteStatus{}, fail(ident.CodeIdentityDrift, name)
		}
	}
	rs := RouteStatus{Route: name, Status: "ok"}
	if status == "partial_index" || status == "budget_exhausted" || cov.Truncated {
		rs.Status, rs.Partial, rs.Limit = "partial", true, status
		if cov.TruncationReason != "" {
			rs.Limit = cov.TruncationReason
		}
	}
	return rs, nil
}

// checkRuntime ties the effective runtime that answered to the frozen binding: the search
// profile and rerank profile the service reports must equal the pins. A search must report them.
func checkRuntime(cov model.SearchCoverage, b store.StoreBinding, required bool, route string) error {
	wantID := model.SearchProfileID(b.Search)
	if required && cov.SearchProfileID != wantID || cov.SearchProfileID != "" && cov.SearchProfileID != wantID {
		return fail(ident.CodeIdentityDrift, route)
	}
	if cov.Rerank != nil && cov.Rerank.ProfileID != "" && cov.Rerank.ProfileID != b.Reranker.ID {
		return fail(ident.CodeIdentityDrift, route)
	}
	return nil
}

func search(ctx context.Context, svc Service, reader model.Auth, p RetrievalPolicy, b store.StoreBinding, want store.StoreIndexIdentity, q question.Question) ([]RawItem, RouteStatus, error) {
	res, err := svc.SearchEvidence(ctx, reader, model.SearchEvidenceRequest{SpaceID: b.SpaceID, Query: q.Query, Strategy: p.Strategy,
		MaxItems: p.SearchItems, MaxTokens: p.SearchMaxTokens, VectorGeneration: want.Evidence.ID})
	if err != nil {
		return nil, RouteStatus{}, fail(ident.CodeRetrievalFailed, "search")
	}
	rs, err := routeOf("search", res.Status, res.Coverage, want.Evidence.ID)
	if err != nil {
		return nil, RouteStatus{}, err
	}
	if err := checkRuntime(res.Coverage, b, len(res.Hits) > 0, "search"); err != nil {
		return nil, RouteStatus{}, err
	}
	var out []RawItem
	for _, h := range res.Hits {
		for _, sp := range h.Spans {
			quote, err := svc.OpenSpan(ctx, reader, sp)
			if err != nil {
				return nil, RouteStatus{}, fail(ident.CodeRetrievalFailed, "search")
			}
			out = append(out, RawItem{Span: sp, Text: quote.Text, Role: quote.Role, Time: srcTime(quote.OccurredAt)})
		}
	}
	return out, rs, nil
}

func recall(ctx context.Context, svc Service, reader model.Auth, p RetrievalPolicy, b store.StoreBinding, want store.StoreIndexIdentity, q question.Question) ([]model.RecallItem, RouteStatus, error) {
	gen := ""
	if want.Belief != nil {
		gen = want.Belief.ID
	}
	res, err := svc.Recall(ctx, reader, model.RecallRequest{SpaceID: b.SpaceID, Queries: []string{q.Query}, Strategy: p.Strategy,
		MaxItems: p.RecallItems, MaxTokens: p.RecallMaxTokens, VectorGeneration: gen})
	if err != nil {
		return nil, RouteStatus{}, fail(ident.CodeRetrievalFailed, "recall")
	}
	rs, err := routeOf("recall", res.Status, res.Coverage, gen)
	if err != nil {
		return nil, RouteStatus{}, err
	}
	if err := checkRuntime(res.Coverage, b, false, "recall"); err != nil {
		return nil, RouteStatus{}, err
	}
	for _, r := range res.Coverage.Routes {
		if r.MemoryWatermark != 0 && r.MemoryWatermark != want.MemoryWM {
			return nil, RouteStatus{}, fail(ident.CodeIdentityDrift, "recall")
		}
	}
	return res.Items, rs, nil
}

func evidence(ctx context.Context, svc Service, reader model.Auth, p RetrievalPolicy, recalled []model.RecallItem) ([]EvidenceItem, RouteStatus, error) {
	rs := RouteStatus{Route: "evidence", Status: "ok"}
	var out []EvidenceItem
	for i, it := range recalled {
		if i >= p.EvidenceRefs {
			break
		}
		res, err := svc.Evidence(ctx, reader, model.EvidenceRequest{Ref: it.Ref, MaxItems: p.EvidenceMaxItems, MaxBytes: p.EvidenceBytes, MaxDepth: p.EvidenceMaxDepth})
		if err != nil {
			return nil, RouteStatus{}, fail(ident.CodeRetrievalFailed, "evidence")
		}
		if res.Truncated {
			rs.Status, rs.Partial, rs.Limit = "partial", true, res.TruncationReason
		}
		for _, e := range res.Items {
			if e.Span == nil || e.Quote == "" {
				continue // event-level support has no exact quote
			}
			out = append(out, EvidenceItem{Span: *e.Span, Text: e.Quote, Role: e.Actor, Time: srcTime(e.OccurredAt), ViaMemory: e.Via})
		}
	}
	return out, rs, nil
}
