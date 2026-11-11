package arm

import (
	"encoding/json"
	"strings"
	"testing"

	"aluna/minerva/model"
)

func TestLimitsValidate(t *testing.T) {
	base := Limits{MaxDecisions: 6, MaxTechnicalRetriesPerDecision: 1, MaxToolResultBytes: 100, MaxDeliveredBytes: 500, MaxBootstrapBytes: 50}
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
		{"bootstrap zero is not unlimited but valid", func(l *Limits) { l.MaxBootstrapBytes = 0 }, true},
		{"negative bootstrap", func(l *Limits) { l.MaxBootstrapBytes = -1 }, false},
		{"bootstrap above per-result", func(l *Limits) { l.MaxBootstrapBytes = 101 }, false},
		{"bootstrap above total", func(l *Limits) { l.MaxToolResultBytes = 50; l.MaxDeliveredBytes = 40; l.MaxBootstrapBytes = 41 }, false},
	}
	for _, c := range cases {
		l := base
		c.mut(&l)
		if got := l.Validate() == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

var schema = json.RawMessage(`{"type":"object"}`)

func agentSpec() ArmSpec {
	return ArmSpec{ID: "agent-raw", Version: "1", Kind: KindAgent, PolicyConfig: []byte("x"),
		Tools:     []ToolSpec{{Name: "search_evidence", ArgsSchema: schema}, {Name: "open_span", ArgsSchema: schema}},
		Bootstrap: &ToolSpec{Name: "bootstrap_search", ArgsSchema: schema},
		Limits:    Limits{MaxDecisions: 2, MaxToolResultBytes: 10, MaxDeliveredBytes: 100, MaxBootstrapBytes: 10}}
}

func TestArmSpecValidate(t *testing.T) {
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
		{"no policy config", func(s *ArmSpec) { s.PolicyConfig = nil }, false},
		{"dup tool", func(s *ArmSpec) { s.Tools = append(s.Tools, ToolSpec{Name: "open_span", ArgsSchema: schema}) }, false},
		{"bootstrap duplicates catalog", func(s *ArmSpec) { s.Bootstrap.Name = "open_span" }, false},
		{"missing schema", func(s *ArmSpec) { s.Tools = []ToolSpec{{Name: "a"}} }, false},
		{"bootstrap without cap", func(s *ArmSpec) { s.Limits.MaxBootstrapBytes = 0 }, false},
		{"cap without bootstrap", func(s *ArmSpec) { s.Bootstrap = nil }, false},
		{"no bootstrap no cap", func(s *ArmSpec) { s.Bootstrap = nil; s.Limits.MaxBootstrapBytes = 0 }, true},
	}
	for _, c := range cases {
		s := agentSpec()
		s.Tools = append([]ToolSpec(nil), s.Tools...)
		b := *s.Bootstrap
		s.Bootstrap = &b
		c.mut(&s)
		if got := s.Validate() == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestValidateDecision(t *testing.T) {
	spec := agentSpec()
	cases := []struct {
		name string
		d    Decision
		ok   bool
	}{
		{"model ok", ModelRequest{Input: "q", Schema: []byte("{}")}, true},
		{"model empty", ModelRequest{}, false},
		{"tool ok", ToolRequest{Name: "search_evidence", Args: json.RawMessage(`{"q":1}`)}, true},
		{"bootstrap tool structurally ok", ToolRequest{Name: "bootstrap_search"}, true},
		{"tool unknown", ToolRequest{Name: "shell"}, false},
		{"tool bad args", ToolRequest{Name: "open_span", Args: json.RawMessage(`{`)}, false},
		{"final ok", Final{Answer: []byte("a")}, true},
		{"final empty", Final{}, false},
		{"stop protocol_error", Stop{Code: OutcomeProtocolError}, true},
		{"stop step_limit (executor-only)", Stop{Code: OutcomeStepLimit}, false},
		{"stop budget (executor-only)", Stop{Code: OutcomeBudgetBlocked}, false},
		{"stop final", Stop{Code: OutcomeFinal}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := ValidateDecision(c.d, spec) == nil; got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
	if string((ToolRequest{Name: "x"}).EffectiveArgs()) != "{}" {
		t.Error("empty args must become {}")
	}
}

func TestOrderOK(t *testing.T) {
	spec := agentSpec() // N = 2, bootstrap + two tools
	boot := Step{StepTool, "bootstrap_search"}
	m := Step{Kind: StepModel}
	tool := Step{StepTool, "search_evidence"}
	cases := []struct {
		name string
		hist []Step
		next Step
		ok   bool
	}{
		{"bootstrap first", nil, boot, true},
		{"model first with bootstrap spec rejected", nil, m, false},
		{"model tool first rejected", nil, tool, false},
		{"model after bootstrap", []Step{boot}, m, true},
		{"tool after bootstrap (tool->tool)", []Step{boot}, tool, false},
		{"tool after model", []Step{boot, m}, tool, true},
		{"tool after tool", []Step{boot, m, tool}, tool, false},
		{"model after tool", []Step{boot, m, tool}, m, true},
		{"bootstrap later rejected", []Step{m}, boot, false},
		{"model beyond N", []Step{m, tool, m}, m, false},
		{"tool on last turn is allowed by order (executor makes step_limit)", []Step{m, tool, m}, tool, true},
		{"unknown tool", []Step{m}, Step{StepTool, "shell"}, false},
		{"unknown kind", nil, Step{Kind: "x"}, false},
	}
	for _, c := range cases {
		if got := OrderOK(c.hist, c.next, spec) == nil; got != c.ok {
			t.Errorf("%s: ok=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestOrderOKWithoutBootstrap(t *testing.T) {
	spec := agentSpec()
	spec.Bootstrap = nil
	spec.Limits.MaxBootstrapBytes = 0
	if err := OrderOK(nil, Step{Kind: StepModel}, spec); err != nil {
		t.Errorf("model first without bootstrap must be allowed: %v", err)
	}
	if OrderOK(nil, Step{StepTool, "search_evidence"}, spec) == nil {
		t.Error("tool first without bootstrap must be rejected")
	}
}

func TestResumeBindingMatches(t *testing.T) {
	b := ResumeBinding{SpecDigest: "d", Task: TaskKey{CaseID: "c", Cell: "agent-raw", Replicate: 0},
		StorePin: "p", LastStepHash: "h", StateVersion: 1}
	cases := []struct {
		name string
		got  ResumeBinding
		ok   bool
	}{
		{"same", b, true},
		{"spec digest changed", func() ResumeBinding { x := b; x.SpecDigest = "e"; return x }(), false},
		{"store pin changed", func() ResumeBinding { x := b; x.StorePin = "q"; return x }(), false},
		{"replicate changed", func() ResumeBinding { x := b; x.Task.Replicate = 1; return x }(), false},
		{"last step changed", func() ResumeBinding { x := b; x.LastStepHash = "z"; return x }(), false},
		{"empty digest both", ResumeBinding{}, false},
	}
	for _, c := range cases {
		want := b
		if c.name == "empty digest both" {
			want = ResumeBinding{}
		}
		if got := c.got.Matches(want); got != c.ok {
			t.Errorf("%s: matches=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestHandleTargetValidate(t *testing.T) {
	mem := &model.MemoryRef{Kind: model.RefBelief, ID: "b1", Revision: 1}
	sha := strings.Repeat("ab", 32)
	span := &model.SpanRef{EventID: "e1", Revision: 1, PartIndex: 0, Start: 0, End: 5, PartSHA256: sha}
	withSHA := func(s string) HandleTarget {
		c := *span
		c.PartSHA256 = s
		return HandleTarget{Span: &c}
	}
	cases := []struct {
		name string
		t    HandleTarget
		ok   bool
	}{
		{"memory", HandleTarget{Memory: mem}, true},
		{"span", HandleTarget{Span: span}, true},
		{"both", HandleTarget{Memory: mem, Span: span}, false},
		{"empty", HandleTarget{}, false},
		{"bad memory", HandleTarget{Memory: &model.MemoryRef{Kind: model.RefBelief}}, false},
		{"span without sha", withSHA(""), false},
		{"span sha not hex", withSHA("not-a-sha"), false},
		{"span sha 64 G", withSHA(strings.Repeat("G", 64)), false},
		{"span sha uppercase", withSHA(strings.Repeat("AB", 32)), false},
		{"span sha short", withSHA(sha[:63]), false},
		{"span sha long", withSHA(sha + "a"), false},
		{"bad span", HandleTarget{Span: &model.SpanRef{EventID: "e1", Revision: 1, Start: 3, End: 3}}, false},
	}
	for _, c := range cases {
		if got := c.t.Validate() == nil; got != c.ok {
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
	for _, c := range []ToolCode{ToolOK, ToolNoHit, ToolTruncated, ToolRefused, ToolRouteFailed, ToolUnavailable} {
		if !c.Valid() {
			t.Errorf("%q should be valid", c)
		}
	}
	if ToolCode("").Valid() || ToolCode("other").Valid() {
		t.Error("unknown tool code valid")
	}
}
