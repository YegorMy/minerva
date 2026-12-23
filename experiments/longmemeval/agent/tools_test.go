package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/model"
)

// fakeSvc: belief b1 can drill down to one quote, b2 has no evidence.
type fakeSvc struct{ err error }

func belief(id string) model.MemoryRef {
	return model.MemoryRef{Kind: model.RefBelief, ID: id, Revision: 1}
}

func (f fakeSvc) Recall(context.Context, model.Auth, model.RecallRequest) (model.RecallResult, error) {
	return model.RecallResult{Status: "matches", Items: []model.RecallItem{{Ref: belief("b1"), Text: "likes tea", Status: "active", CanDrillDown: true}}}, f.err
}

func (f fakeSvc) Evidence(_ context.Context, _ model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error) {
	if req.Ref.ID != "b1" {
		return model.EvidenceResult{Ref: req.Ref}, f.err
	}
	s := model.SpanRef{EventID: "e1", Revision: 1, End: 5}
	return model.EvidenceResult{Ref: req.Ref, Items: []model.EvidenceItem{{Span: &s, Quote: "I drink tea", Actor: "user"}}}, f.err
}

func (f fakeSvc) SearchEvidence(context.Context, model.Auth, model.SearchEvidenceRequest) (model.SearchEvidenceResult, error) {
	return model.SearchEvidenceResult{Status: "route_failed"}, f.err
}

func (fakeSvc) OpenSpan(context.Context, model.Auth, model.SpanRef) (model.SpanQuote, error) {
	return model.SpanQuote{}, nil
}

// The dispatcher: per-call outcomes are typed codes, infrastructure failures are errors.
func TestDispatchCodesAndErrors(t *testing.T) {
	tl := &tools{open: func(context.Context) (Service, func() error, error) {
		return fakeSvc{}, func() error { return nil }, nil
	}}
	span := arm.HandleTarget{Span: &model.SpanRef{EventID: "e1", Revision: 1, End: 5}}
	b1, b2 := belief("b1"), belief("b2")
	for _, c := range []struct {
		name string
		call arm.ToolCall
		want arm.ToolCode
	}{
		{"belief with evidence", arm.ToolCall{Name: "evidence", Args: json.RawMessage(`{"handle":"h1"}`), Target: &arm.HandleTarget{Memory: &b1}}, arm.ToolOK},
		{"belief without evidence", arm.ToolCall{Name: "evidence", Args: json.RawMessage(`{"handle":"h2"}`), Target: &arm.HandleTarget{Memory: &b2}}, arm.ToolUnavailable},
		{"span handle", arm.ToolCall{Name: "evidence", Args: json.RawMessage(`{"handle":"h3"}`), Target: &span}, arm.ToolRefused},
		{"empty query", arm.ToolCall{Name: "recall", Args: json.RawMessage(`{"query":""}`)}, arm.ToolRefused},
		{"recall", arm.ToolCall{Name: "recall", Args: json.RawMessage(`{"query":"tea"}`)}, arm.ToolOK},
	} {
		if res, err := tl.Dispatch(context.Background(), c.call); err != nil || res.Code != c.want {
			t.Errorf("%s: code %s err %v, want %s", c.name, res.Code, err, c.want)
		}
	}
	// A failed route and a service error both stop the run; neither is a tool code.
	if _, err := tl.Dispatch(context.Background(), arm.ToolCall{Name: "search_evidence", Args: json.RawMessage(`{"query":"tea"}`)}); err == nil {
		t.Error("route_failed became a tool result")
	}
	boom := errors.New("embedder down")
	tl.open = func(context.Context) (Service, func() error, error) {
		return fakeSvc{err: boom}, func() error { return nil }, nil
	}
	if _, err := tl.Dispatch(context.Background(), arm.ToolCall{Name: "recall", Args: json.RawMessage(`{"query":"tea"}`)}); !errors.Is(err, boom) {
		t.Errorf("service error: %v", fmt.Sprint(err))
	}
}
