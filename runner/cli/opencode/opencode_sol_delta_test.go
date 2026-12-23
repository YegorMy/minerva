package opencode_test

import (
	"context"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

func TestSolDeltaIncompleteLastStep(t *testing.T) {
	stream := okStream + "\n" + `{"type":"step_start","part":{}}
{"type":"reasoning","part":{"text":"continuing"}}`
	b, _ := newB(t, echo(stream), nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == runner.StatusOK {
		t.Fatalf("unfinished final step accepted: payload=%s input=%v", res.Payload, *res.Usage.InputTokens)
	}
}
