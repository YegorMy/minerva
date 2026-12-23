package claude_test

import (
	"context"
	"github.com/YegorMy/minerva/runner"
	"strings"
	"testing"
)

func TestSolReviewToolUseInArray(t *testing.T) {
	stream := `[{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"true"}}]}},` + okJSON + `]`
	b, _ := newB(t, echo(stream), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e == nil && r.Status == runner.StatusOK {
		t.Fatal("actual tool_use event was ignored before successful result")
	}
}
func TestSolReviewToolUseStop(t *testing.T) {
	b, _ := newB(t, echo(strings.Replace(okJSON, `"end_turn"`, `"tool_use"`, 1)), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e == nil && r.Status == runner.StatusOK {
		t.Fatal("tool_use stop reason accepted as success")
	}
}
func TestSolReviewUnknownCacheCannotBecomeKnownTotal(t *testing.T) {
	s := strings.Replace(okJSON, `,"cache_creation_input_tokens":20`, "", 1)
	b, _ := newB(t, echo(s), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e != nil {
		t.Fatal(e)
	}
	if r.Usage.InputTokens != nil {
		t.Fatalf("total prompt reported as known with cache write unknown: %d", *r.Usage.InputTokens)
	}
}

func TestPassiveEventArrayAccepted(t *testing.T) {
	stream := `[{"type":"system","subtype":"init"},{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}},` + okJSON + `]`
	b, _ := newB(t, echo(stream), nil)
	if r, _ := runner.Run(context.Background(), b, req()); r.Status != runner.StatusOK {
		t.Fatalf("%+v", r)
	}
}

func TestUnknownEventTypeFailsClosed(t *testing.T) {
	b, _ := newB(t, echo(`[{"type":"mystery"},`+okJSON+`]`), nil)
	if r, _ := runner.Run(context.Background(), b, req()); r.Status == runner.StatusOK {
		t.Fatal("unknown event accepted")
	}
}
