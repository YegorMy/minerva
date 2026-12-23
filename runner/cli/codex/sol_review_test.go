package codex_test

import (
	"context"
	"github.com/YegorMy/minerva/runner"
	"testing"
)

func TestSolReviewMultipleTurnsNotLastOnly(t *testing.T) {
	b, _ := newB(t, echo(okStream+"\n"+okStream), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e != nil {
		return
	}
	if r.Status == runner.StatusOK && r.Usage.InputTokens != nil && *r.Usage.InputTokens == 120 {
		t.Fatal("two complete turns reported as only last turn's usage")
	}
}
func TestSolReviewUnknownActionItemIsNotSuccess(t *testing.T) {
	b, _ := newB(t, echo(`{"type":"item.completed","item":{"type":"permission_request","text":"synthetic"}}`+"\n"+okStream), nil)
	r, e := runner.Run(context.Background(), b, req())
	if e == nil && r.Status == runner.StatusOK {
		t.Fatal("permission item ignored before success")
	}
}

func TestTwoTurnsAggregate(t *testing.T) {
	b, _ := newB(t, echo(okStream+"\n"+okStream), nil)
	r, _ := runner.Run(context.Background(), b, req())
	if r.Status != runner.StatusOK || *r.Usage.InputTokens != 240 || *r.Usage.OutputTokens != 14 {
		t.Fatalf("%+v", r)
	}
}

func TestTurnWithoutUsageMakesTotalUnknown(t *testing.T) {
	b, _ := newB(t, echo(okStream+"\n"+`{"type":"turn.started"}`+"\n"+`{"type":"turn.completed"}`), nil)
	r, _ := runner.Run(context.Background(), b, req())
	if r.Usage.InputTokens != nil || r.Usage.OutputTokens != nil {
		t.Fatalf("%+v", r.Usage)
	}
}

func TestUnknownNonActionItemFailsClosed(t *testing.T) {
	b, _ := newB(t, echo(`{"type":"item.completed","item":{"type":"mystery"}}`+"\n"+okStream), nil)
	if r, _ := runner.Run(context.Background(), b, req()); r.Status == runner.StatusOK {
		t.Fatal("accepted")
	}
}
