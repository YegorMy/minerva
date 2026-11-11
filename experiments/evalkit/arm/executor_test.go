package arm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armtest"
	"aluna/minerva/model"
)

const store = "store-1"

var ctx = context.Background()

func item(i int, text string) arm.ToolItem {
	return arm.ToolItem{Target: arm.HandleTarget{Span: &model.SpanRef{EventID: fmt.Sprintf("e%d", i),
		Revision: 1, Start: 0, End: 5, PartSHA256: strings.Repeat("ab", 32)}}, Text: text}
}

// spec builds an agent spec; boot adds the bootstrap tool. Lines render as 10 bytes
// ("[h1] aaaa\n") so caps are easy to reason about.
func spec(n, retries, perResult, total, bootCap int, boot bool) arm.ArmSpec {
	s := arm.ArmSpec{ID: "agent-x", Version: "1", Kind: arm.KindAgent, PolicyConfig: []byte("p"),
		Tools: []arm.ToolSpec{{Name: "search", ArgsSchema: json.RawMessage(`{}`)},
			{Name: "evidence", ArgsSchema: json.RawMessage(`{}`)}},
		Limits: arm.Limits{MaxDecisions: n, MaxTechnicalRetriesPerDecision: retries,
			MaxToolResultBytes: perResult, MaxDeliveredBytes: total}}
	if boot {
		s.Bootstrap = &arm.ToolSpec{Name: "pack", ArgsSchema: json.RawMessage(`{}`)}
		s.Limits.MaxBootstrapBytes = bootCap
	}
	return s
}

func okRes(items ...arm.ToolItem) arm.ToolResult {
	return arm.ToolResult{Code: arm.ToolOK, Items: items}
}

// defaultTools: pack -> e1,e2; search -> e3; evidence -> the requested target.
func defaultTools(call arm.ToolCall) arm.ToolResult {
	switch call.Name {
	case "pack":
		return okRes(item(1, "aaaa"), item(2, "aaaa"))
	case "search":
		return okRes(item(3, "bbbb"))
	case "evidence":
		if call.Target != nil {
			return okRes(arm.ToolItem{Target: *call.Target, Text: "evid"})
		}
	}
	return arm.ToolResult{Code: arm.ToolNoHit}
}

func pl(s string) arm.CallResult { return arm.CallResult{Status: arm.CallOK, Payload: []byte(s)} }
func toolP(name, args string) arm.CallResult {
	return pl(fmt.Sprintf(`{"op":"tool","name":%q,"args":%s}`, name, args))
}
func finalP(cited ...string) arm.CallResult {
	b, _ := json.Marshal(cited)
	return pl(fmt.Sprintf(`{"op":"final","answer":"x","cited":%s}`, b))
}
func st(s arm.CallStatus) arm.CallResult { return arm.CallResult{Status: s} }

func taskFor(s arm.ArmSpec) arm.TaskKey {
	return arm.TaskKey{CaseID: "c1", Cell: string(s.ID), Replicate: 0}
}

func input() arm.CaseInput {
	return arm.CaseInput{CaseID: "c1", StorePin: store, Question: "what?", QueryNow: "2026-01-01"}
}

func run(t *testing.T, w *armtest.World, s arm.ArmSpec) arm.Outcome {
	t.Helper()
	out, err := w.Executor("digest-1").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return out
}

// base: bootstrap(0) model(1)->tool, search(2), model(3)->final cites h1.
func baseScript() map[int][]arm.CallResult {
	return map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {finalP("h1")}}
}

func newWorld(script map[int][]arm.CallResult, admMax int, crash *armtest.Crasher) *armtest.World {
	return armtest.NewWorld(script, admMax, store, defaultTools, crash)
}

func TestHappyLoopAndCounters(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeFinal || out.Final == nil {
		t.Fatalf("outcome %+v", out)
	}
	if out.Decisions != 2 || out.ToolCalls != 2 || out.Retries != 0 {
		t.Errorf("counters %+v", out)
	}
	if want := 20 + 10; out.DeliveredBytes != want {
		t.Errorf("delivered %d want %d", out.DeliveredBytes, want)
	}
	if w.Model.Paid != 2 || len(w.Adm.Admitted) != 2 || len(w.Tools.Dispatched) != 2 {
		t.Errorf("paid=%d admitted=%d dispatched=%d", w.Model.Paid, len(w.Adm.Admitted), len(w.Tools.Dispatched))
	}
	if len(out.TranscriptSHA256) != 64 {
		t.Errorf("transcript sha %q", out.TranscriptSHA256)
	}
}

func TestTranscriptDeterministic(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	a := run(t, newWorld(baseScript(), -1, nil), s)
	b := run(t, newWorld(baseScript(), -1, nil), s)
	if a.TranscriptSHA256 != b.TranscriptSHA256 {
		t.Error("same run, different transcript")
	}
	alt := baseScript()
	alt[3] = []arm.CallResult{finalP("h2")}
	c := run(t, newWorld(alt, -1, nil), s)
	if c.TranscriptSHA256 == a.TranscriptSHA256 {
		t.Error("different answer, same transcript")
	}
}

func TestStepLimit(t *testing.T) {
	cases := []struct {
		name         string
		n            int
		script       map[int][]arm.CallResult
		wantCode     arm.TerminalOutcome
		paid, dispat int
	}{
		{"tool on decision N=2", 2, map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {toolP("search", `{}`)}},
			arm.OutcomeStepLimit, 2, 2},
		{"tool on decision N=1", 1, map[int][]arm.CallResult{1: {toolP("search", `{}`)}}, arm.OutcomeStepLimit, 1, 1},
		{"final on decision N=2 allowed", 2, map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {finalP()}},
			arm.OutcomeFinal, 2, 2},
	}
	for _, c := range cases {
		w := newWorld(c.script, -1, nil)
		out := run(t, w, spec(c.n, 0, 100, 1000, 100, true))
		if out.Code != c.wantCode || w.Model.Paid != c.paid || len(w.Tools.Dispatched) != c.dispat {
			t.Errorf("%s: code=%s paid=%d dispatched=%d", c.name, out.Code, w.Model.Paid, len(w.Tools.Dispatched))
		}
	}
}

// badArm emits a scripted decision sequence ignoring observations.
type badArm struct {
	spec arm.ArmSpec
	decs []arm.Decision
	i    int
}

func (b *badArm) Spec() arm.ArmSpec { return b.spec }
func (b *badArm) next() (arm.State, arm.Decision, error) {
	d := b.decs[b.i]
	b.i++
	return arm.State{Version: 1}, d, nil
}
func (b *badArm) Begin(arm.CaseInput) (arm.State, arm.Decision, error) { return b.next() }
func (b *badArm) Advance(arm.State, arm.Observation) (arm.State, arm.Decision, error) {
	return b.next()
}

func TestProtocolViolations(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	mreq := arm.ModelRequest{Input: "q", Schema: []byte("{}")}
	cases := []struct {
		name     string
		decs     []arm.Decision
		dispatch int
	}{
		{"tool after tool", []arm.Decision{arm.ToolRequest{Name: "pack"}, arm.ToolRequest{Name: "search"}}, 1},
		{"bootstrap later", []arm.Decision{arm.ToolRequest{Name: "pack"}, mreq, arm.ToolRequest{Name: "pack"}}, 1},
		{"model first despite bootstrap", []arm.Decision{mreq}, 0},
		{"final without a model decision", []arm.Decision{arm.ToolRequest{Name: "pack"}, arm.Final{Answer: []byte("a")}}, 1},
		{"unknown tool", []arm.Decision{arm.ToolRequest{Name: "shell"}}, 0},
		{"stop budget_blocked from arm", []arm.Decision{arm.Stop{Code: arm.OutcomeBudgetBlocked}}, 0},
		{"stop step_limit from arm", []arm.Decision{arm.Stop{Code: arm.OutcomeStepLimit}}, 0},
		{"stop protocol_error", []arm.Decision{arm.Stop{Code: arm.OutcomeProtocolError}}, 0},
	}
	for _, c := range cases {
		w := newWorld(map[int][]arm.CallResult{1: {pl(`{}`)}}, -1, nil)
		b := &badArm{spec: s, decs: c.decs}
		out, err := w.Executor("d").Run(ctx, b, taskFor(s), input())
		if err != nil || out.Code != arm.OutcomeProtocolError || len(w.Tools.Dispatched) != c.dispatch {
			t.Errorf("%s: out=%v err=%v dispatched=%d", c.name, out.Code, err, len(w.Tools.Dispatched))
		}
	}
}

func TestScriptedStops(t *testing.T) {
	for _, op := range []string{`{"op":"stop"}`, `{"op":"stop_budget"}`} {
		w := newWorld(map[int][]arm.CallResult{1: {pl(op)}}, -1, nil)
		if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != arm.OutcomeProtocolError {
			t.Errorf("%s -> %s", op, out.Code)
		}
	}
}

func TestTechnicalRetries(t *testing.T) {
	cases := []struct {
		name    string
		max     int
		seq     []arm.CallResult
		code    arm.TerminalOutcome
		paid    int
		retries int
	}{
		{"transport twice then ok", 2, []arm.CallResult{st(arm.CallFailedTransport), st(arm.CallFailedTransport), finalP()},
			arm.OutcomeFinal, 3, 2},
		{"retries exhausted", 1, []arm.CallResult{st(arm.CallFailedTransport), st(arm.CallFailedTransport), finalP()},
			arm.OutcomeFailed, 2, 2},
		{"refused is not retried", 3, []arm.CallResult{st(arm.CallRefused), finalP()}, arm.OutcomeFailed, 1, 0},
		{"schema_invalid is not retried", 3, []arm.CallResult{st(arm.CallSchemaInvalid), finalP()}, arm.OutcomeProtocolError, 1, 0},
		{"non-JSON payload is not retried", 3, []arm.CallResult{pl(`not json`), finalP()}, arm.OutcomeProtocolError, 1, 0},
	}
	for _, c := range cases {
		w := newWorld(map[int][]arm.CallResult{0: c.seq}, -1, nil)
		out := run(t, w, spec(3, c.max, 100, 1000, 100, false))
		if out.Code != c.code || w.Model.Paid != c.paid || len(w.Adm.Admitted) != c.paid || out.Retries != c.retries {
			t.Errorf("%s: code=%s paid=%d admitted=%d retries=%d", c.name, out.Code, w.Model.Paid, len(w.Adm.Admitted), out.Retries)
		}
		// A terminal is never retried on rerun.
		paid := w.Model.Paid
		again := run(t, w, spec(3, c.max, 100, 1000, 100, false))
		if again.Code != out.Code || w.Model.Paid != paid {
			t.Errorf("%s: rerun changed outcome/paid", c.name)
		}
	}
}

func TestUnknownIsTerminalAndHeld(t *testing.T) {
	s := spec(6, 3, 100, 1000, 100, true)
	w := newWorld(map[int][]arm.CallResult{1: {st(arm.CallUnknown), toolP("search", `{}`)}}, -1, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeUnknown || w.Model.Paid != 1 || len(w.Adm.Held) != 1 {
		t.Fatalf("code=%s paid=%d held=%v", out.Code, w.Model.Paid, w.Adm.Held)
	}
	if again := run(t, w, s); again.Code != arm.OutcomeUnknown || w.Model.Paid != 1 || len(w.Tools.Dispatched) != 1 {
		t.Errorf("unknown resent or dependent turn ran: %+v", again)
	}
}

func TestAdmissionRefusalMidLoop(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	w := newWorld(baseScript(), 1, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeBudgetBlocked || out.Decisions != 1 || out.ToolCalls != 2 {
		t.Fatalf("outcome %+v", out)
	}
	committed := 0
	for _, r := range w.Journal.Records(taskFor(s)) {
		if r.Committed {
			committed++
		}
	}
	if committed != 3 || w.Model.Paid != 1 {
		t.Errorf("committed=%d paid=%d", committed, w.Model.Paid)
	}
}

func TestAdmissionBeforeEveryAttempt(t *testing.T) {
	// Budget for exactly 2 attempts: the second retry of one decision is refused.
	w := newWorld(map[int][]arm.CallResult{0: {st(arm.CallFailedTransport), st(arm.CallFailedTransport), finalP()}}, 2, nil)
	out := run(t, w, spec(3, 5, 100, 1000, 100, false))
	if out.Code != arm.OutcomeBudgetBlocked || w.Model.Paid != 2 {
		t.Errorf("code=%s paid=%d", out.Code, w.Model.Paid)
	}
}

func TestByteCaps(t *testing.T) {
	// Lines are 10 bytes. Bootstrap sub-cap 15 keeps one of two items.
	s := spec(6, 0, 25, 1000, 15, true)
	w := newWorld(map[int][]arm.CallResult{1: {finalP("h2")}}, -1, nil)
	out := run(t, w, s)
	recs := w.Journal.Records(taskFor(s))
	if recs[0].Tool.Code != arm.ToolTruncated || !recs[0].Tool.Truncated || recs[0].Tool.Covered || recs[0].Tool.DeliveredBytes != 10 {
		t.Errorf("bootstrap sub-cap: %+v", recs[0].Tool)
	}
	if out.Code != arm.OutcomeProtocolError { // h2 was dropped by packing: no citation right
		t.Errorf("citing a dropped candidate: %s", out.Code)
	}

	// Per-result cap 25 keeps two of three; total cap 30 leaves 10 for the repeat.
	three := func(call arm.ToolCall) arm.ToolResult {
		if call.Name == "search" {
			return okRes(item(1, "aaaa"), item(2, "aaaa"), item(3, "aaaa"))
		}
		return defaultTools(call)
	}
	s2 := spec(6, 0, 25, 30, 25, true)
	w2 := armtest.NewWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {toolP("search", `{}`)}, 5: {finalP("h1")}},
		-1, store, three, nil)
	out2 := run(t, w2, s2)
	r := w2.Journal.Records(taskFor(s2))
	if r[0].Tool.DeliveredBytes != 20 || r[2].Tool.DeliveredBytes != 10 || r[2].Tool.Code != arm.ToolTruncated {
		t.Errorf("repeats must count: %d %d %s", r[0].Tool.DeliveredBytes, r[2].Tool.DeliveredBytes, r[2].Tool.Code)
	}
	// Total exhausted: the next search delivers nothing, typed truncated; stays within caps.
	if r[4].Tool.DeliveredBytes != 0 || r[4].Tool.Code != arm.ToolTruncated {
		t.Errorf("exhausted total: %+v", r[4].Tool)
	}
	if out2.DeliveredBytes != 30 || out2.Code != arm.OutcomeFinal {
		t.Errorf("out2 %+v", out2)
	}
}

func TestTypedToolCodes(t *testing.T) {
	for _, code := range []arm.ToolCode{arm.ToolNoHit, arm.ToolUnavailable, arm.ToolRouteFailed, arm.ToolRefused} {
		h := func(call arm.ToolCall) arm.ToolResult {
			if call.Name == "search" {
				return arm.ToolResult{Code: code}
			}
			return defaultTools(call)
		}
		s := spec(6, 0, 100, 1000, 100, true)
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {finalP()}}, -1, store, h, nil)
		out := run(t, w, s)
		recs := w.Journal.Records(taskFor(s))
		if out.Code != arm.OutcomeFinal || recs[2].Tool.Code != code || recs[2].Tool.Covered {
			t.Errorf("%s: code=%s got=%s", code, out.Code, recs[2].Tool.Code)
		}
	}
}

func TestBootstrapFailureTerminals(t *testing.T) {
	cases := []struct {
		code arm.ToolCode
		want arm.TerminalOutcome
	}{
		{arm.ToolRouteFailed, arm.OutcomeFailed},
		{arm.ToolRefused, arm.OutcomeToolRefused},
	}
	for _, c := range cases {
		h := func(arm.ToolCall) arm.ToolResult { return arm.ToolResult{Code: c.code} }
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {finalP()}}, -1, store, h, nil)
		if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != c.want || w.Model.Paid != 0 {
			t.Errorf("%s: %s paid=%d", c.code, out.Code, w.Model.Paid)
		}
	}
	// no_hit bootstrap is a normal result: the model still runs.
	h := func(arm.ToolCall) arm.ToolResult { return arm.ToolResult{Code: arm.ToolNoHit} }
	w := armtest.NewWorld(map[int][]arm.CallResult{1: {finalP()}}, -1, store, h, nil)
	if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != arm.OutcomeFinal {
		t.Errorf("no_hit bootstrap: %s", out.Code)
	}
}

func TestHandleAndCursorRefusals(t *testing.T) {
	raw := func(call arm.ToolCall) arm.ToolResult {
		r := defaultTools(call)
		if call.Name == "pack" {
			r.NextCursor = "raw1"
		}
		return r
	}
	tok := string(arm.CursorToken("h1", store, "raw1"))
	cases := []struct {
		name     string
		args     string
		refused  bool
		rawCur   string
		dispatch int
	}{
		{"valid handle and cursor", fmt.Sprintf(`{"handle":"h1","cursor":%q}`, tok), false, "raw1", 2},
		{"foreign handle", `{"handle":"h99"}`, true, "", 1},
		{"cursor bound to another handle", fmt.Sprintf(`{"handle":"h2","cursor":%q}`, tok), true, "", 1},
		{"guessed cursor", `{"handle":"h1","cursor":"c-guess"}`, true, "", 1},
		{"cursor without handle", fmt.Sprintf(`{"cursor":%q}`, tok), true, "", 1},
	}
	for _, c := range cases {
		s := spec(6, 0, 200, 1000, 200, true)
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {toolP("evidence", c.args)}, 3: {finalP()}}, -1, store, raw, nil)
		out := run(t, w, s)
		rec := w.Journal.Records(taskFor(s))[2]
		if out.Code != arm.OutcomeFinal || (rec.Tool.Code == arm.ToolRefused) != c.refused || len(w.Tools.Dispatched) != c.dispatch {
			t.Errorf("%s: code=%s tool=%s dispatched=%d", c.name, out.Code, rec.Tool.Code, len(w.Tools.Dispatched))
		}
		if !c.refused && w.Tools.Dispatched[1].RawCursor != c.rawCur {
			t.Errorf("%s: dispatcher raw cursor %q", c.name, w.Tools.Dispatched[1].RawCursor)
		}
	}
}

func TestRepeatedTargetReusesHandle(t *testing.T) {
	h := func(call arm.ToolCall) arm.ToolResult {
		if call.Name == "search" {
			return okRes(item(1, "aaaa"))
		}
		return defaultTools(call)
	}
	s := spec(6, 0, 100, 1000, 100, true)
	w := armtest.NewWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {finalP("h1")}}, -1, store, h, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeFinal || !strings.HasPrefix(string(w.Journal.Records(taskFor(s))[2].Tool.Result), "[h1] ") {
		t.Errorf("repeat must reuse h1: %+v", out)
	}
}

func TestCitations(t *testing.T) {
	cases := []struct {
		name   string
		answer arm.CallResult
		code   arm.TerminalOutcome
	}{
		{"delivered", finalP("h1", "h3"), arm.OutcomeFinal},
		{"never delivered", finalP("h9"), arm.OutcomeProtocolError},
		{"cache differs from answer", pl(`{"op":"final","answer":"x","cited":["h1"],"cache":["h2"]}`), arm.OutcomeProtocolError},
		{"cache equals answer", pl(`{"op":"final","answer":"x","cited":["h1"],"cache":["h1"]}`), arm.OutcomeFinal},
	}
	for _, c := range cases {
		w := newWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {c.answer}}, -1, nil)
		if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != c.code {
			t.Errorf("%s: %s", c.name, out.Code)
		}
	}
}

func TestCitationCheck(t *testing.T) {
	tbl := arm.NewMemHandleTable(arm.TaskKey{CaseID: "c", Cell: "x"})
	h1, _ := tbl.Issue(item(1, "").Target)
	cases := []struct {
		name           string
		parsed, cached []arm.Handle
		ok             bool
	}{
		{"delivered", []arm.Handle{h1}, nil, true},
		{"delivered with matching cache", []arm.Handle{h1}, []arm.Handle{h1}, true},
		{"foreign inside answer, cache clean", []arm.Handle{h1, "h7"}, []arm.Handle{h1}, false},
		{"cache extra", []arm.Handle{h1}, []arm.Handle{h1, "h1"}, false},
		{"none", nil, nil, true},
		{"undelivered", []arm.Handle{"h2"}, nil, false},
	}
	for _, c := range cases {
		if got := arm.CitationCheck(c.parsed, c.cached, tbl) == nil; got != c.ok {
			t.Errorf("%s: ok=%v want %v", c.name, got, c.ok)
		}
	}
}

func TestSnapshotDrift(t *testing.T) {
	h := func(call arm.ToolCall) arm.ToolResult {
		r := defaultTools(call)
		r.StoreIdentity = "store-2"
		return r
	}
	w := armtest.NewWorld(baseScript(), -1, store, h, nil)
	if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != arm.OutcomeDrift || w.Model.Paid != 0 {
		t.Errorf("code=%s paid=%d", out.Code, w.Model.Paid)
	}
}

func TestResumeIdentityAndBinding(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	first := run(t, w, s)
	paid, disp := w.Model.Paid, len(w.Tools.Dispatched)

	// Plain rerun replays with no new effects and the same transcript.
	again := run(t, w, s)
	if again.TranscriptSHA256 != first.TranscriptSHA256 || w.Model.Paid != paid || len(w.Tools.Dispatched) != disp {
		t.Errorf("replay not pure: %+v", again)
	}

	// Different question: step 0 identity differs.
	in := input()
	in.Question = "other?"
	out, err := w.Executor("digest-1").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), in)
	if err != nil || out.Code != arm.OutcomeDrift {
		t.Errorf("question drift: %v %v", out.Code, err)
	}
}

func TestResumeBindingSpecDigest(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	crash := &armtest.Crasher{Point: "journal.commit_tool_after", After: 1}
	w := newWorld(baseScript(), -1, crash)
	if _, err := w.Executor("digest-1").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input()); !errors.Is(err, armtest.ErrCrash) {
		t.Fatalf("expected crash, got %v", err)
	}
	paid, disp := w.Model.Paid, len(w.Tools.Dispatched)
	out, err := w.Executor("digest-CHANGED").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil || out.Code != arm.OutcomeDrift || w.Model.Paid != paid || len(w.Tools.Dispatched) != disp {
		t.Errorf("binding mismatch must block effects: %+v %v", out, err)
	}
}

func TestCrashResume(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	ref := newWorld(baseScript(), -1, nil)
	want := run(t, ref, s)

	points := []struct {
		point string
		after int
	}{
		{"journal.after_register", 0}, // before admission of bootstrap
		{"journal.after_register", 1}, // model step registered, before admit
		{"journal.after_register", 2}, // tool step registered
		{"admission.after_admit", 0},  // admitted, before call
		{"model.after_call", 0},       // paid, result lost before commit
		{"journal.commit_model_before", 0},
		{"journal.commit_model_after", 0}, // committed model decision
		{"tools.after_dispatch", 0},       // bootstrap dispatched, before commit
		{"tools.after_dispatch", 1},       // search dispatched, before commit
		{"journal.commit_tool_before", 1},
		{"journal.commit_tool_after", 0},
		{"journal.commit_tool_after", 1}, // after tool commit
	}
	for _, p := range points {
		crash := &armtest.Crasher{Point: p.point, After: p.after}
		w := newWorld(baseScript(), -1, crash)
		ex := &armtest.ScriptedAgent{ArmSpec: s}
		if _, err := w.Executor("digest-1").Run(ctx, ex, taskFor(s), input()); !errors.Is(err, armtest.ErrCrash) {
			t.Errorf("%v: expected crash, got %v", p, err)
			continue
		}
		out, err := w.Executor("digest-1").Run(ctx, ex, taskFor(s), input())
		if err != nil {
			t.Errorf("%v: resume: %v", p, err)
			continue
		}
		if out.Code != arm.OutcomeFinal || out.TranscriptSHA256 != want.TranscriptSHA256 {
			t.Errorf("%v: transcript differs: %+v", p, out)
		}
		if w.Model.Paid != ref.Model.Paid || len(w.Adm.Admitted) != len(ref.Adm.Admitted) {
			t.Errorf("%v: duplicate paid call: paid=%d admitted=%d", p, w.Model.Paid, len(w.Adm.Admitted))
		}
		if p.point == "journal.commit_tool_after" && len(w.Tools.Dispatched) != len(ref.Tools.Dispatched) {
			t.Errorf("%v: committed tool re-dispatched", p)
		}
		if out.Decisions != want.Decisions || out.ToolCalls != want.ToolCalls || out.DeliveredBytes != want.DeliveredBytes {
			t.Errorf("%v: counters %+v want %+v", p, out, want)
		}
	}
}

func TestCommittedModelDecisionNotRecalled(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	crash := &armtest.Crasher{Point: "journal.commit_model_after", After: 0}
	w := newWorld(baseScript(), -1, crash)
	ex := &armtest.ScriptedAgent{ArmSpec: s}
	_, _ = w.Executor("d").Run(ctx, ex, taskFor(s), input())
	w.Model.Script = map[int][]arm.CallResult{} // step 1 must come from the journal, not the model
	_, _ = w.Executor("d").Run(ctx, ex, taskFor(s), input())
	if w.Model.Paid != 1 || len(w.Tools.Dispatched) != 2 {
		t.Errorf("committed decision re-called: paid=%d", w.Model.Paid)
	}
}

// --- static arm ---

func staticSpec() arm.ArmSpec {
	return arm.ArmSpec{ID: "static-x", Version: "1", Kind: arm.KindStatic, PolicyConfig: []byte("p"),
		Bootstrap: &arm.ToolSpec{Name: "pack", ArgsSchema: json.RawMessage(`{}`)},
		Limits:    arm.Limits{MaxDecisions: 1, MaxToolResultBytes: 100, MaxDeliveredBytes: 100, MaxBootstrapBytes: 100}}
}

func newStatic() *arm.StaticArm {
	return &arm.StaticArm{ArmSpec: staticSpec(),
		Render: func(packed []byte, in arm.CaseInput) (arm.ModelRequest, error) {
			return arm.ModelRequest{Instructions: "static", Input: "Q:" + in.Question + "\n" + string(packed), Schema: []byte(`{}`)}, nil
		},
		Parse: func(p []byte) (arm.Final, error) {
			var d struct {
				Answer string `json:"answer"`
			}
			if err := json.Unmarshal(p, &d); err != nil || d.Answer == "" {
				return arm.Final{}, errors.New("no answer")
			}
			return arm.Final{Answer: p}, nil
		}}
}

func staticRun(t *testing.T, w *armtest.World) arm.Outcome {
	t.Helper()
	a := newStatic()
	out, err := w.Executor("digest-s").Run(ctx, a, arm.TaskKey{CaseID: "c1", Cell: "static-x"}, input())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStaticHappyPath(t *testing.T) {
	w := newWorld(map[int][]arm.CallResult{1: {pl(`{"answer":"a"}`)}}, -1, nil)
	out := staticRun(t, w)
	if out.Code != arm.OutcomeFinal || out.Decisions != 1 || out.ToolCalls != 1 || w.Model.Paid != 1 {
		t.Fatalf("%+v paid=%d", out, w.Model.Paid)
	}
	req := w.Model.Requests[arm.AttemptRef{Task: arm.TaskKey{CaseID: "c1", Cell: "static-x"}, Step: 1}.ID()]
	if !strings.Contains(req.Input, "Q:what?") || !strings.Contains(req.Input, "[h1] aaaa") {
		t.Errorf("rendered request %q", req.Input)
	}
}

func TestStaticParserProtocolError(t *testing.T) {
	w := newWorld(map[int][]arm.CallResult{1: {pl(`{"nope":1}`)}}, -1, nil)
	if out := staticRun(t, w); out.Code != arm.OutcomeProtocolError {
		t.Errorf("parser failure: %s", out.Code)
	}
}

func TestStaticArmUnit(t *testing.T) {
	a := newStatic()
	if err := a.Spec().Validate(); err != nil {
		t.Fatal(err)
	}
	s0, d0, err := a.Begin(input())
	tr, ok := d0.(arm.ToolRequest)
	if err != nil || !ok || tr.Name != "pack" || s0.Version < 1 {
		t.Fatalf("Begin: %v %v %v", s0, d0, err)
	}
	_, d1, err := a.Advance(s0, arm.ToolObservation{Code: arm.ToolRouteFailed})
	if err != nil {
		t.Fatal(err)
	}
	if stop, ok := d1.(arm.Stop); !ok || stop.Code != arm.OutcomeProtocolError {
		t.Errorf("failed pack must stop: %v", d1)
	}
	_, d2, _ := a.Advance(s0, arm.ToolObservation{Code: arm.ToolNoHit})
	if _, ok := d2.(arm.ModelRequest); !ok {
		t.Errorf("no_hit still renders the request: %v", d2)
	}
}

// --- handle table ---

func TestMemHandleTable(t *testing.T) {
	task := arm.TaskKey{CaseID: "c", Cell: "x"}
	a, b := arm.NewMemHandleTable(task), arm.NewMemHandleTable(arm.TaskKey{CaseID: "c", Cell: "y"})
	mem := arm.HandleTarget{Memory: &model.MemoryRef{Kind: model.RefBelief, ID: "b1", Revision: 2}}
	h1, err := a.Issue(item(1, "").Target)
	h2, _ := a.Issue(mem)
	again, _ := a.Issue(item(1, "").Target)
	if err != nil || h1 != "h1" || h2 != "h2" || again != h1 {
		t.Fatalf("sequential/reuse: %q %q %q %v", h1, h2, again, err)
	}
	if _, err := a.Issue(arm.HandleTarget{}); err == nil {
		t.Error("invalid target issued")
	}
	if got, ok := a.Resolve("h2"); !ok || got.Memory == nil || got.Memory.Revision != 2 {
		t.Errorf("resolve %v %v", got, ok)
	}
	if _, ok := b.Resolve("h1"); ok {
		t.Error("handle leaked across tables")
	}
	if _, ok := a.Resolve("h3"); ok {
		t.Error("undelivered handle resolved")
	}
	pv := a.Preview([]arm.HandleTarget{item(9, "").Target, item(1, "").Target, item(9, "").Target, item(8, "").Target})
	if len(pv) != 4 || pv[0] != "h3" || pv[1] != "h1" || pv[2] != "h3" || pv[3] != "h4" || a.Len() != 2 {
		t.Errorf("preview %v len=%d", pv, a.Len())
	}
	c := a.IssueCursor(h1, "snap", "raw")
	if raw, ok := a.ResolveCursor(h1, "snap", c); !ok || raw != "raw" {
		t.Errorf("cursor roundtrip %q %v", raw, ok)
	}
	for name, fn := range map[string]func() bool{
		"other handle":   func() bool { _, ok := a.ResolveCursor(h2, "snap", c); return ok },
		"other snapshot": func() bool { _, ok := a.ResolveCursor(h1, "snap2", c); return ok },
		"guessed":        func() bool { _, ok := a.ResolveCursor(h1, "snap", "c-x"); return ok },
		"other table":    func() bool { _, ok := b.ResolveCursor(h1, "snap", c); return ok },
	} {
		if fn() {
			t.Errorf("cursor accepted: %s", name)
		}
	}
}

func TestAttemptIDUnambiguous(t *testing.T) {
	base := arm.AttemptRef{Task: arm.TaskKey{CaseID: "a", Cell: "b", Replicate: 1}, Step: 2, Ordinal: 3}
	if base.ID() != base.ID() {
		t.Fatal("not deterministic")
	}
	vary := []arm.AttemptRef{
		{Task: arm.TaskKey{CaseID: "a/b", Cell: "c"}},
		{Task: arm.TaskKey{CaseID: "a", Cell: "b/c"}},
		{Task: arm.TaskKey{CaseID: "a", Cell: "b", Replicate: 2}, Step: 2, Ordinal: 3},
		{Task: base.Task, Step: 3, Ordinal: 3},
		{Task: base.Task, Step: 2, Ordinal: 4},
		{Task: arm.TaskKey{CaseID: "a", Cell: "b", Replicate: 1}, Step: 23},
		{Task: arm.TaskKey{CaseID: "a", Cell: "b", Replicate: 12}, Step: 3},
		base,
	}
	seen := map[string]int{}
	for i, v := range vary {
		if j, dup := seen[v.ID()]; dup {
			t.Errorf("attempt %d collides with %d", i, j)
		}
		seen[v.ID()] = i
	}
}

// A wrong-config run never mutates the journal: no terminal is persisted and the
// original configuration still completes.
func TestDriftDoesNotMutate(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	want := run(t, w, s)
	before := w.Journal.Records(taskFor(s))
	for name, a := range map[string]arm.Arm{
		"stop mid prefix":     &solStopAfterBootstrap{&armtest.ScriptedAgent{ArmSpec: s}},
		"final in prefix":     &badArm{spec: s, decs: []arm.Decision{arm.ToolRequest{Name: "pack"}, arm.Final{Answer: []byte("x")}}},
		"invalid in prefix":   &badArm{spec: s, decs: []arm.Decision{arm.ToolRequest{Name: "pack"}, arm.ToolRequest{Name: "shell"}}},
		"order break in step": &badArm{spec: s, decs: []arm.Decision{arm.ToolRequest{Name: "pack"}, arm.ToolRequest{Name: "search"}}},
	} {
		// Same digest: only the replay contradiction can reveal the wrong arm.
		out, err := w.Executor("digest-1").Run(ctx, a, taskFor(s), input())
		if err != nil || out.Code != arm.OutcomeDrift {
			t.Errorf("%s: %v %v", name, out.Code, err)
		}
	}
	js, _ := w.Journal.Load(ctx, taskFor(s))
	if js.Terminal != "" || len(js.Steps) != len(before) {
		t.Errorf("journal mutated: terminal=%q", js.Terminal)
	}
	if again := run(t, w, s); again.Code != arm.OutcomeFinal || again.TranscriptSHA256 != want.TranscriptSHA256 {
		t.Errorf("original rerun damaged: %+v", again)
	}
}

func TestReplayRejectsTamperedRecords(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	raw := func(call arm.ToolCall) arm.ToolResult {
		r := defaultTools(call)
		if call.Name == "pack" {
			r.NextCursor = "raw1"
		}
		return r
	}
	cases := map[string]func(recs []arm.StepRecord){
		"tool result bytes": func(r []arm.StepRecord) { r[0].Tool.Result[0] = 'X' },
		"tool code":         func(r []arm.StepRecord) { r[0].Tool.Code = arm.ToolTruncated },
		"covered flag":      func(r []arm.StepRecord) { r[0].Tool.Covered = !r[0].Tool.Covered },
		"store identity":    func(r []arm.StepRecord) { r[0].Tool.IndexIdentity = "other" },
		"part sha":          func(r []arm.StepRecord) { r[0].Targets[0].Span.PartSHA256 = strings.Repeat("cd", 32) },
		"cursor raw":        func(r []arm.StepRecord) { r[0].Cursor.Raw = "raw2" },
		"model payload and sha": func(r []arm.StepRecord) {
			r[1].Model.Payload = []byte(`{"op":"final","answer":"z"}`)
			r[1].Model.SHA256 = "x"
		},
	}
	for name, mutate := range cases {
		w := armtest.NewWorld(baseScript(), -1, store, raw, nil)
		if out := run(t, w, s); out.Code != arm.OutcomeFinal {
			t.Fatalf("%s: setup %s", name, out.Code)
		}
		mutate(w.Journal.Records(taskFor(s)))
		if out := run(t, w, s); out.Code != arm.OutcomeDrift {
			t.Errorf("%s: tampered journal accepted: %s", name, out.Code)
		}
	}
}

// Pinned policy: a truncated result never carries a cursor (no paging contract yet).
func TestNextCursorDroppedWhenTruncated(t *testing.T) {
	cases := map[string]func(arm.ToolCall) arm.ToolResult{
		"cut by cap": func(arm.ToolCall) arm.ToolResult {
			r := okRes(item(1, "aaaa"), item(2, "aaaa"), item(3, "aaaa"))
			r.NextCursor = "raw"
			return r
		},
		"dispatcher reports truncated": func(arm.ToolCall) arm.ToolResult {
			r := okRes(item(1, "aaaa"))
			r.Code, r.NextCursor = arm.ToolTruncated, "raw"
			return r
		},
	}
	for name, h := range cases {
		s := spec(6, 0, 25, 1000, 25, true)
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {finalP()}}, -1, store, h, nil)
		run(t, w, s)
		rec := w.Journal.Records(taskFor(s))[0]
		if rec.Cursor != nil || strings.Contains(string(rec.Tool.Result), "next_cursor") || rec.Tool.Code != arm.ToolTruncated {
			t.Errorf("%s: cursor must not be issued on truncation: %+v", name, rec.Tool)
		}
	}
}

func TestMissingConfigBindingWithStateIsDrift(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	run(t, w, s)
	other := spec(6, 1, 100, 1000, 100, true)
	other.ID = "agent-y"
	in := input()
	// A task with steps but no config binding cannot be adopted: simulate by a fresh
	// journal key that was registered without BindConfig.
	k := arm.TaskKey{CaseID: "c1", Cell: "agent-y"}
	if _, err := w.Journal.Register(ctx, k, arm.StepIdentity{Index: 0, Kind: arm.StepTool, Tool: "pack", RequestSHA256: "x", Snapshot: store}); err != nil {
		t.Fatal(err)
	}
	out, err := w.Executor("digest-1").Run(ctx, &armtest.ScriptedAgent{ArmSpec: other}, k, in)
	if err != nil || out.Code != arm.OutcomeDrift {
		t.Errorf("unbound task with steps: %v %v", out.Code, err)
	}
}
