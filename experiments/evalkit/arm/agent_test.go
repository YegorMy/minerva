package arm_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
)

// The scripted payloads: "tool:<name>", "final", anything else is unparseable.
func decide(p []byte) (arm.Decision, error) {
	s := string(p)
	switch {
	case strings.HasPrefix(s, "tool:"):
		return arm.ToolRequest{Name: strings.TrimPrefix(s, "tool:")}, nil
	case s == "final":
		return arm.Final{Answer: []byte(`{"answer":"a"}`)}, nil
	}
	return nil, errors.New("bad action")
}

func TestAgentArm(t *testing.T) {
	spec := arm.ArmSpec{ID: "agent-x", Version: "1", Kind: arm.KindAgent, PolicyConfig: []byte("p"),
		Tools:  []arm.ToolSpec{{Name: "search", ArgsSchema: json.RawMessage(`{}`)}},
		Limits: arm.Limits{MaxDecisions: 2, MaxToolResultBytes: 100, MaxDeliveredBytes: 1000, MaxModelInputBytes: 100000}}
	a := &arm.AgentArm{ArmSpec: spec, Instructions: "ins", Schema: []byte(`{}`), Decide: decide}
	st, d, err := a.Begin(arm.CaseInput{Question: "what?", QueryNow: "2026-01-01"})
	req, ok := d.(arm.ModelRequest)
	if err != nil || !ok || req.Instructions != "ins" || req.Input != "Question date: 2026-01-01\nQuestion: what?" {
		t.Fatalf("begin: %T %+v %v", d, d, err)
	}
	st, d, _ = a.Advance(st, arm.ModelObservation{Payload: []byte("tool:search")})
	if tr, ok := d.(arm.ToolRequest); !ok || tr.Name != "search" {
		t.Fatalf("tool decision: %+v", d)
	}
	_, d, _ = a.Advance(st, arm.ToolObservation{Code: arm.ToolOK, Result: []byte("[h1] fact\n")})
	in := d.(arm.ModelRequest).Input
	for _, want := range []string{"Question: what?", "Your action: tool:search", "Result of search (ok):\n[h1] fact"} {
		if !strings.Contains(in, want) {
			t.Errorf("history lacks %q:\n%s", want, in)
		}
	}
	if _, d, _ = a.Advance(st, arm.ModelObservation{Payload: []byte("final")}); d.Kind() != "final" {
		t.Errorf("final: %+v", d)
	}
	if _, d, _ = a.Advance(st, arm.ModelObservation{Payload: []byte("???")}); d != (arm.Stop{Code: arm.OutcomeProtocolError}) {
		t.Errorf("bad action: %+v", d)
	}
}
