package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/model"
)

// bootstrapTool is the first call of agent-drill: recall of the question itself. The model
// uses "recall" for later queries; both reach the same code.
const bootstrapTool = "recall_start"

// Service is the part of *minerva.Service the tools use.
type Service interface {
	Recall(ctx context.Context, auth model.Auth, req model.RecallRequest) (model.RecallResult, error)
	Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error)
	SearchEvidence(ctx context.Context, auth model.Auth, req model.SearchEvidenceRequest) (model.SearchEvidenceResult, error)
	OpenSpan(ctx context.Context, auth model.Auth, ref model.SpanRef) (model.SpanQuote, error)
}

// tools dispatches the agent tools of one case. Infrastructure failures (an embedder down, a
// timeout) are returned as errors so the run stops and a restart retries; only a real
// per-call outcome becomes a typed tool code.
type tools struct {
	c      Case
	policy retrieve.RetrievalPolicy
	reader model.Auth
}

func newTools(c Case) *tools {
	return &tools{c: c, policy: retrieve.DefaultH1(), reader: model.Auth{Principal: "lme-agent", Spaces: []string{c.SpaceID}}}
}

// Dispatch implements arm.ToolDispatcher.
func (t *tools) Dispatch(ctx context.Context, call arm.ToolCall) (arm.ToolResult, error) {
	res := arm.ToolResult{StoreIdentity: t.c.StorePin}
	var args struct{ Query, Question string }
	if json.Unmarshal(call.Args, &args) != nil {
		res.Code = arm.ToolRefused
		return res, nil
	}
	var items []arm.ToolItem
	var truncated bool
	var err error
	switch call.Name {
	case bootstrapTool:
		items, err = t.recall(ctx, args.Question)
	case "recall", "search_evidence":
		if args.Query == "" {
			res.Code = arm.ToolRefused
			return res, nil
		}
		if call.Name == "recall" {
			items, err = t.recall(ctx, args.Query)
		} else {
			items, err = t.search(ctx, args.Query)
		}
	case "evidence":
		if call.Target == nil || call.Target.Memory == nil { // only a belief handle opens
			res.Code = arm.ToolRefused
			return res, nil
		}
		if items, truncated, err = t.evidence(ctx, *call.Target.Memory); err == nil && len(items) == 0 {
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

func date(t *time.Time) string {
	if t == nil {
		return "undated"
	}
	return t.Format("2006-01-02")
}

func (t *tools) recall(ctx context.Context, query string) ([]arm.ToolItem, error) {
	r, err := t.c.Svc.Recall(ctx, t.reader, model.RecallRequest{SpaceID: t.c.SpaceID, Queries: []string{query}, Strategy: t.policy.Strategy,
		MaxItems: t.policy.RecallItems, MaxTokens: t.policy.RecallMaxTokens, VectorGeneration: t.c.BeliefGen})
	if err == nil {
		err = badRoute(r.Status)
	}
	var items []arm.ToolItem
	for _, it := range r.Items {
		ref := it.Ref
		text := fmt.Sprintf("belief (%s, %s): %s", it.Status, date(it.OccurredAt), it.Text)
		if it.CanDrillDown {
			text += " [can drill down]"
		}
		items = append(items, arm.ToolItem{Target: arm.HandleTarget{Memory: &ref}, Text: text})
	}
	return items, err
}

func (t *tools) evidence(ctx context.Context, ref model.MemoryRef) ([]arm.ToolItem, bool, error) {
	r, err := t.c.Svc.Evidence(ctx, t.reader, model.EvidenceRequest{Ref: ref, MaxItems: t.policy.EvidenceMaxItems,
		MaxBytes: t.policy.EvidenceBytes, MaxDepth: t.policy.EvidenceMaxDepth})
	var items []arm.ToolItem
	for _, e := range r.Items {
		if e.Span != nil && e.Quote != "" { // event-level support has no exact quote
			items = append(items, arm.ToolItem{Target: arm.HandleTarget{Span: e.Span}, Text: quote(e.Actor, e.OccurredAt, e.Quote)})
		}
	}
	return items, r.Truncated, err
}

func (t *tools) search(ctx context.Context, query string) ([]arm.ToolItem, error) {
	r, err := t.c.Svc.SearchEvidence(ctx, t.reader, model.SearchEvidenceRequest{SpaceID: t.c.SpaceID, Query: query, Strategy: t.policy.Strategy,
		MaxItems: t.policy.SearchItems, MaxTokens: t.policy.SearchMaxTokens, VectorGeneration: t.c.EvidenceGen})
	if err == nil {
		err = badRoute(r.Status)
	}
	if err != nil {
		return nil, err
	}
	var items []arm.ToolItem
	for _, h := range r.Hits {
		for _, sp := range h.Spans {
			q, err := t.c.Svc.OpenSpan(ctx, t.reader, sp)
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
	return fmt.Sprintf("(%s, %s) %s", role, date(at), text)
}
