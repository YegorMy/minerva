package opencode_test

import (
	"context"
	"github.com/YegorMy/minerva/runner"
	"testing"
)

func TestSolReviewNeedsCompletion(t *testing.T) {
	b, _ := newB(t, echo(`{"type":"text","part":{"text":"{\"a\":1}"}}`), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e == nil && r.Status == runner.StatusOK {
		t.Fatal("text-only stream accepted with no completed step")
	}
}
func TestSolReviewTruncationIsNotSuccess(t *testing.T) {
	stream := `{"type":"text","part":{"text":"{\"a\":1}"}}
{"type":"step_finish","part":{"reason":"length","tokens":{"input":10,"output":5,"reasoning":0,"cache":{"read":0,"write":0}}}}`
	b, _ := newB(t, echo(stream), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e == nil && r.Status == runner.StatusOK {
		t.Fatal("truncated step accepted as successful generation")
	}
}
func TestSolReviewMissingStepUsageIsNotZero(t *testing.T) {
	b, _ := newB(t, echo(okStream+"\n"+`{"type":"step_finish","part":{}}`), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e != nil {
		t.Fatal(e)
	}
	if r.Usage.InputTokens != nil || r.Usage.OutputTokens != nil {
		t.Fatal("partial known step usage reported as complete aggregate")
	}
}

func TestFinishReasons(t *testing.T) {
	for reason, code := range map[string]runner.ErrorCode{"length": runner.CodeTruncated, "content-filter": runner.CodeRefusal, "tool-calls": runner.CodeToolCall, "weird": runner.CodeMalformedResponse, "": runner.CodeMalformedResponse} {
		s := `{"type":"text","part":{"text":"{\"a\":1}"}}` + "\n" + `{"type":"step_finish","part":{"reason":"` + reason + `"}}`
		b, _ := newB(t, echo(s), nil)
		if r, _ := runner.Run(context.Background(), b, req()); r.ErrorCode != code {
			t.Fatalf("%q: %+v", reason, r)
		}
	}
}

func TestMissingCacheMakesInputUnknown(t *testing.T) {
	s := `{"type":"text","part":{"text":"{\"a\":1}"}}` + "\n" + `{"type":"step_finish","part":{"reason":"stop","tokens":{"input":10,"output":5}}}`
	b, _ := newB(t, echo(s), nil)
	r, _ := runner.Run(context.Background(), b, req())
	if r.Status != runner.StatusOK || r.Usage.InputTokens != nil || r.Usage.OutputTokens == nil {
		t.Fatalf("%+v", r)
	}
}
