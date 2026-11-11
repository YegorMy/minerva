package arm

import (
	"encoding/json"
	"testing"
)

func TestLimitsValidate(t *testing.T) {
	base := Limits{MaxDecisions: 6, MaxTechnicalRetriesPerDecision: 1, MaxToolResultBytes: 100, MaxDeliveredBytes: 500}
	cases := []struct {
		name string
		mut  func(*Limits)
		ok   bool
	}{
		{"valid", func(*Limits) {}, true},
		{"zero decisions", func(l *Limits) { l.MaxDecisions = 0 }, false},
		{"negative retries", func(l *Limits) { l.MaxTechnicalRetriesPerDecision = -1 }, false},
		{"negative bytes", func(l *Limits) { l.MaxDeliveredBytes = -1 }, false},
		{"result above delivered", func(l *Limits) { l.MaxToolResultBytes = 501 }, false},
	}
	for _, c := range cases {
		l := base
		c.mut(&l)
		if got := l.Validate() == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestArmSpecValidate(t *testing.T) {
	agent := ArmSpec{ID: "agent-raw", Version: "1", Kind: KindAgent, Identity: []byte("x"),
		Tools:  []ToolSpec{{Name: "search_evidence"}},
		Limits: Limits{MaxDecisions: 6, MaxToolResultBytes: 10, MaxDeliveredBytes: 100}}
	cases := []struct {
		name string
		mut  func(*ArmSpec)
		ok   bool
	}{
		{"valid", func(*ArmSpec) {}, true},
		{"no id", func(s *ArmSpec) { s.ID = "" }, false},
		{"bad kind", func(s *ArmSpec) { s.Kind = "x" }, false},
		{"static with N>1", func(s *ArmSpec) { s.Kind = KindStatic }, false},
		{"static N=1", func(s *ArmSpec) { s.Kind = KindStatic; s.Limits.MaxDecisions = 1 }, true},
		{"no identity", func(s *ArmSpec) { s.Identity = nil }, false},
		{"dup tool", func(s *ArmSpec) { s.Tools = append(s.Tools, ToolSpec{Name: "search_evidence"}) }, false},
	}
	for _, c := range cases {
		s := agent
		s.Tools = append([]ToolSpec(nil), agent.Tools...)
		c.mut(&s)
		if got := s.Validate() == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestValidateDecision(t *testing.T) {
	spec := ArmSpec{Tools: []ToolSpec{{Name: "recall"}}}
	cases := []struct {
		name string
		d    Decision
		ok   bool
	}{
		{"model ok", ModelRequest{Input: "q", Schema: []byte("{}")}, true},
		{"model empty", ModelRequest{}, false},
		{"tool ok", ToolRequest{Name: "recall", Args: json.RawMessage(`{"q":1}`)}, true},
		{"tool unknown", ToolRequest{Name: "shell"}, false},
		{"tool bad args", ToolRequest{Name: "recall", Args: json.RawMessage(`{`)}, false},
		{"final ok", Final{Answer: []byte("a")}, true},
		{"final empty", Final{}, false},
		{"stop step_limit", Stop{Code: OutcomeStepLimit}, true},
		{"stop budget (executor-only)", Stop{Code: OutcomeBudgetBlocked}, false},
		{"stop final", Stop{Code: OutcomeFinal}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := ValidateDecision(c.d, spec) == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestOutcomeAndToolCodeValid(t *testing.T) {
	for _, o := range []TerminalOutcome{OutcomeFinal, OutcomeStepLimit, OutcomeBudgetBlocked, OutcomeFailed,
		OutcomeUnknown, OutcomeProtocolError, OutcomeToolRefused, OutcomeDrift} {
		if !o.Valid() {
			t.Errorf("%q should be valid", o)
		}
	}
	if TerminalOutcome("").Valid() || TerminalOutcome("nope").Valid() {
		t.Error("unknown outcome valid")
	}
	for _, c := range []ToolCode{ToolOK, ToolNoHit, ToolTruncated, ToolRefused, ToolRouteFailed} {
		if !c.Valid() {
			t.Errorf("%q should be valid", c)
		}
	}
	if ToolCode("").Valid() {
		t.Error("empty tool code valid")
	}
}
