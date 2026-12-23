package codex_test

import (
	"context"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

func TestSolDeltaIncompleteLastTurn(t *testing.T) {
	stream := okStream + "\n" + `{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"{\"a\":2}"}}`
	b, _ := newB(t, echo(stream), nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == runner.StatusOK {
		t.Fatalf("unfinished final turn accepted: payload=%s input=%v", res.Payload, *res.Usage.InputTokens)
	}
}
