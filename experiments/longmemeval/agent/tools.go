package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/model"
)

// Service is the part of *minerva.Service the tools use.
type Service interface {
	Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (model.RecallResult, error)
	Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error)
	SearchEvidence(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error)
	OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error)
}

// tools dispatches the agent tools of one case. Each call opens the case store, verifies it
// against its pin and closes it, as the static pack tool does. Infrastructure failures (an
// embedder down, a timeout) are returned as errors so the run stops and a restart retries;
// only a real per-call outcome becomes a typed tool code.
type tools struct {
	c      static.Case
	policy retrieve.RetrievalPolicy
	reader model.Auth
	open   func(ctx context.Context) (Service, func() error, error) // a seam for tests
}

func newTools(c static.Case) *tools {
	t := &tools{c: c, policy: retrieve.DefaultH1(), reader: model.Auth{Principal: "lme-agent", Spaces: []string{c.Binding.SpaceID}}}
	t.open = func(ctx context.Context) (Service, func() error, error) {
		svc, err := store.Open(ctx, c.Binding)
		if err != nil {
			return nil, nil, err
		}
		if err = store.Verify(ctx, svc, c.Binding, c.Index); err != nil {
			svc.Close()
			return nil, nil, err
		}
		return svc, svc.Close, nil
	}
	return t
}

// Dispatch implements arm.ToolDispatcher.
func (t *tools) Dispatch(ctx context.Context, call arm.ToolCall) (arm.ToolResult, error) {
	res := arm.ToolResult{StoreIdentity: string(t.c.Index.ID())}
	var args struct{ Query, Question string }
	if json.Unmarshal(call.Args, &args) != nil {
		res.Code = arm.ToolRefused
		return res, nil
	}
	svc, closeSvc, err := t.open(ctx)
	if err != nil {
		return res, err
	}
	defer closeSvc()
	var items []arm.ToolItem
	var truncated bool
	switch call.Name {
	case "recall_start": // the bootstraps retrieve the question itself; the model's later calls use the plain names
		items, err = t.recall(ctx, svc, args.Question)
	case "search_start":
		items, err = t.search(ctx, svc, args.Question)
	case "recall", "search_evidence":
		if args.Query == "" {
			res.Code = arm.ToolRefused
			return res, nil
		}
		if call.Name == "recall" {
			items, err = t.recall(ctx, svc, args.Query)
		} else {
			items, err = t.search(ctx, svc, args.Query)
		}
	case "evidence":
		if call.Target == nil || call.Target.Memory == nil { // only a belief handle opens
			res.Code = arm.ToolRefused
			return res, nil
		}
		if items, truncated, err = t.evidence(ctx, svc, *call.Target.Memory); err == nil && len(items) == 0 {
			res.Code = arm.ToolUnavailable
			return res, nil
		}
	default:
		return res, fmt.Errorf("agent: unknown tool %q", call.Name)
	}
	if err != nil {
		return res, err
	}
	res.Items, res.Code = items, arm.ToolOK
	switch {
	case len(items) == 0:
		res.Code = arm.ToolNoHit
	case truncated:
		res.Code = arm.ToolTruncated
	}
	return res, nil
}

func badRoute(status string) error {
	if strings.Contains(status, "failed") || strings.Contains(status, "unavailable") {
		return fmt.Errorf("agent: route %s", status)
	}
	return nil
}

// when renders a source or belief time by its own precision, in the floating wall-clock
// form lme-framing/1 describes.
func when(t *time.Time, p model.TimePrecision) string {
	if t == nil {
		return "undated"
	}
	if s, ok := retrieve.RenderTime(*t, p); ok {
		return s
	}
	return "undated"
}

func (t *tools) beliefGen() string {
	if t.c.Index.Belief == nil {
		return ""
	}
	return t.c.Index.Belief.ID
}

func (t *tools) recall(ctx context.Context, svc Service, query string) ([]arm.ToolItem, error) {
	r, err := svc.Recall(ctx, t.reader, model.RecallRequest{SpaceID: t.c.Binding.SpaceID, Queries: []string{query}, Strategy: t.policy.Strategy,
		MaxItems: t.policy.RecallItems, MaxTokens: t.policy.RecallMaxTokens, VectorGeneration: t.beliefGen()})
	if err == nil {
		err = badRoute(r.Status)
	}
	var items []arm.ToolItem
	for _, it := range r.Items {
		ref := it.Ref
		text := fmt.Sprintf("belief (%s, %s): %s", it.Status, when(it.OccurredAt, it.OccurredAtPrecision), it.Text)
		if it.CanDrillDown {
			text += " [can drill down]"
		}
		items = append(items, arm.ToolItem{Target: arm.HandleTarget{Memory: &ref}, Text: text})
	}
	return items, err
}

func (t *tools) evidence(ctx context.Context, svc Service, ref model.MemoryRef) ([]arm.ToolItem, bool, error) {
	r, err := svc.Evidence(ctx, t.reader, model.EvidenceRequest{Ref: ref, MaxItems: t.policy.EvidenceMaxItems,
		MaxBytes: t.policy.EvidenceBytes, MaxDepth: t.policy.EvidenceMaxDepth})
	var items []arm.ToolItem
	for _, e := range r.Items {
		if e.Span != nil && e.Quote != "" { // event-level support has no exact quote
			items = append(items, arm.ToolItem{Target: arm.HandleTarget{Span: e.Span}, Text: quote(e.Actor, e.OccurredAt, e.Quote)})
		}
	}
	return items, r.Truncated, err
}

func (t *tools) search(ctx context.Context, svc Service, query string) ([]arm.ToolItem, error) {
	r, err := svc.SearchEvidence(ctx, t.reader, model.SearchEvidenceRequest{SpaceID: t.c.Binding.SpaceID, Query: query, Strategy: t.policy.Strategy,
		MaxItems: t.policy.SearchItems, MaxTokens: t.policy.SearchMaxTokens, VectorGeneration: t.c.Index.Evidence.ID})
	if err == nil {
		err = badRoute(r.Status)
	}
	if err != nil {
		return nil, err
	}
	var items []arm.ToolItem
	for _, h := range r.Hits {
		for _, sp := range h.Spans {
			q, err := svc.OpenSpan(ctx, t.reader, sp)
			if err != nil {
				return nil, err
			}
			sp := sp
			items = append(items, arm.ToolItem{Target: arm.HandleTarget{Span: &sp}, Text: quote(q.Role, q.OccurredAt, q.Text)})
		}
	}
	return items, nil
}

func quote(role string, at *time.Time, text string) string {
	return fmt.Sprintf("(%s, %s) %s", role, when(at, model.PrecisionInstant), text)
}
