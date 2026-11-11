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
		Revision: 1, Start: 0, End: 5}}, Text: text}
}

// spec builds an agent spec; boot adds the bootstrap tool. A rendered line such as
// "[h1] aaaa\n" is 10 bytes, which keeps the byte caps easy to follow.
func spec(n, retries, perResult, total, bootCap int, boot bool) arm.ArmSpec {
	s := arm.ArmSpec{ID: "agent-x", Version: "1", Kind: arm.KindAgent, PolicyConfig: []byte("p"),
		Tools: []arm.ToolSpec{{Name: "search", ArgsSchema: json.RawMessage(`{}`)},
			{Name: "evidence", ArgsSchema: json.RawMessage(`{}`)}},
		Limits: arm.Limits{MaxDecisions: n, MaxTechnicalRetriesPerDecision: retries,
			MaxToolResultBytes: perResult, MaxDeliveredBytes: total, MaxModelInputBytes: 100000}}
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
	return arm.TaskKey{CaseID: "c1", Cell: string(s.ID)}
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

// baseScript: bootstrap(0) model(1)->tool, search(2), model(3)->final citing h1.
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
	if out.Decisions != 2 || out.ToolCalls != 2 || out.Retries != 0 || out.DeliveredBytes != 30 {
		t.Errorf("counters %+v", out)
	}
	if w.Model.Paid != 2 || len(w.Adm.Admitted) != 2 || len(w.Tools.Dispatched) != 2 {
		t.Errorf("paid=%d admitted=%d dispatched=%d", w.Model.Paid, len(w.Adm.Admitted), len(w.Tools.Dispatched))
	}
}

// N counts model decisions including the final; a tool chosen on decision N is not
// executed and costs no extra call.
func TestStepLimit(t *testing.T) {
	w := newWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {toolP("search", `{}`)}}, -1, nil)
	out := run(t, w, spec(2, 0, 100, 1000, 100, true))
	if out.Code != arm.OutcomeStepLimit || w.Model.Paid != 2 || len(w.Tools.Dispatched) != 2 {
		t.Errorf("code=%s paid=%d dispatched=%d", out.Code, w.Model.Paid, len(w.Tools.Dispatched))
	}
	w = newWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {finalP()}}, -1, nil)
	if out := run(t, w, spec(2, 0, 100, 1000, 100, true)); out.Code != arm.OutcomeFinal {
		t.Errorf("a final on decision N is allowed: %s", out.Code)
	}
}

// badArm emits a fixed decision sequence, ignoring observations.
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

// The pinned order bootstrap -> model -> [tool -> model]...; an arm may only stop with
// protocol_error.
func TestPinnedOrderAndStops(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	mreq := arm.ModelRequest{Input: "q", Schema: []byte("{}")}
	cases := map[string][]arm.Decision{
		"tool after tool":               {arm.ToolRequest{Name: "pack"}, arm.ToolRequest{Name: "search"}},
		"model first despite bootstrap": {mreq},
		"final without a model":         {arm.ToolRequest{Name: "pack"}, arm.Final{Answer: []byte("a")}},
		"stop that is not protocol":     {arm.Stop{Code: arm.OutcomeBudgetBlocked}},
	}
	for name, decs := range cases {
		w := newWorld(map[int][]arm.CallResult{1: {pl(`{}`)}}, -1, nil)
		out, err := w.Executor("d").Run(ctx, &badArm{spec: s, decs: decs}, taskFor(s), input())
		if err != nil || out.Code != arm.OutcomeProtocolError || len(w.Tools.Dispatched) > 1 {
			t.Errorf("%s: out=%v err=%v dispatched=%d", name, out.Code, err, len(w.Tools.Dispatched))
		}
	}
}

// Only transport failures are retried, up to the per-decision cap; every attempt is
// admitted first.
func TestTechnicalRetries(t *testing.T) {
	cases := []struct {
		name    string
		max     int
		seq     []arm.CallResult
		code    arm.TerminalOutcome
		paid    int
		retries int
	}{
		{"transport twice then ok", 2, []arm.CallResult{st(arm.CallFailedTransport), st(arm.CallFailedTransport), finalP()}, arm.OutcomeFinal, 3, 2},
		{"retries exhausted", 1, []arm.CallResult{st(arm.CallFailedTransport), st(arm.CallFailedTransport), finalP()}, arm.OutcomeFailed, 2, 2},
		{"refused is not retried", 3, []arm.CallResult{st(arm.CallRefused), finalP()}, arm.OutcomeFailed, 1, 0},
		{"schema_invalid is not retried", 3, []arm.CallResult{st(arm.CallSchemaInvalid), finalP()}, arm.OutcomeProtocolError, 1, 0},
	}
	for _, c := range cases {
		w := newWorld(map[int][]arm.CallResult{0: c.seq}, -1, nil)
		out := run(t, w, spec(3, c.max, 100, 1000, 100, false))
		if out.Code != c.code || w.Model.Paid != c.paid || len(w.Adm.Admitted) != c.paid || out.Retries != c.retries {
			t.Errorf("%s: code=%s paid=%d admitted=%d retries=%d", c.name, out.Code, w.Model.Paid, len(w.Adm.Admitted), out.Retries)
		}
	}
}

// Unknown is terminal: never resent, the reserve stays held, no dependent turn runs, and
// a rerun returns the same terminal without paying again.
func TestUnknownIsTerminalAndHeld(t *testing.T) {
	s := spec(6, 3, 100, 1000, 100, true)
	w := newWorld(map[int][]arm.CallResult{1: {st(arm.CallUnknown), toolP("search", `{}`)}}, -1, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeUnknown || w.Model.Paid != 1 || len(w.Adm.Held) != 1 {
		t.Fatalf("code=%s paid=%d held=%v", out.Code, w.Model.Paid, w.Adm.Held)
	}
	if again := run(t, w, s); again.Code != arm.OutcomeUnknown || w.Model.Paid != 1 || len(w.Tools.Dispatched) != 1 {
		t.Errorf("unknown resent or a dependent turn ran: %+v", again)
	}
}

// A refused admission ends the task budget_blocked and keeps the earlier steps.
func TestAdmissionRefusalMidLoop(t *testing.T) {
	w := newWorld(baseScript(), 1, nil)
	out := run(t, w, spec(6, 0, 100, 1000, 100, true))
	if out.Code != arm.OutcomeBudgetBlocked || out.Decisions != 1 || out.ToolCalls != 2 || w.Model.Paid != 1 {
		t.Errorf("outcome %+v paid=%d", out, w.Model.Paid)
	}
}

func TestInputTooLargeIsRefusedBeforeAdmission(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	s.Limits.MaxModelInputBytes = 5
	w := newWorld(baseScript(), -1, nil)
	out := run(t, w, s)
	if out.Code != arm.OutcomeProtocolError || len(w.Adm.Admitted) != 0 || w.Model.Paid != 0 || len(w.Journal.Records(taskFor(s))) != 1 {
		t.Errorf("code=%s admitted=%d paid=%d", out.Code, len(w.Adm.Admitted), w.Model.Paid)
	}
}

// Byte caps: the bootstrap sub-cap, the per-result cap and the total cap (repeats count).
// Truncation keeps whole items; a dropped item gets no handle, so it cannot be cited.
func TestByteCaps(t *testing.T) {
	s := spec(6, 0, 25, 1000, 15, true) // bootstrap keeps one of two 10-byte items
	w := newWorld(map[int][]arm.CallResult{1: {finalP("h2")}}, -1, nil)
	out := run(t, w, s)
	rec := w.Journal.Records(taskFor(s))[0].Tool
	if rec.Code != arm.ToolTruncated || rec.Covered || rec.DeliveredBytes != 10 {
		t.Errorf("bootstrap sub-cap: %+v", rec)
	}
	if out.Code != arm.OutcomeProtocolError {
		t.Errorf("citing a dropped item: %s", out.Code)
	}

	three := func(call arm.ToolCall) arm.ToolResult {
		if call.Name == "search" {
			return okRes(item(1, "aaaa"), item(2, "aaaa"), item(3, "aaaa"))
		}
		return defaultTools(call)
	}
	s = spec(6, 0, 25, 30, 25, true) // total 30: bootstrap 20, then 10, then nothing
	w = armtest.NewWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {toolP("search", `{}`)}, 5: {finalP("h1")}}, -1, store, three, nil)
	out = run(t, w, s)
	r := w.Journal.Records(taskFor(s))
	if r[0].Tool.DeliveredBytes != 20 || r[2].Tool.DeliveredBytes != 10 || r[4].Tool.DeliveredBytes != 0 || out.DeliveredBytes != 30 || out.Code != arm.OutcomeFinal {
		t.Errorf("total cap: %d %d %d out=%+v", r[0].Tool.DeliveredBytes, r[2].Tool.DeliveredBytes, r[4].Tool.DeliveredBytes, out)
	}
}

// no_hit, unavailable, route_failed and refused stay distinct; a failed or refused
// bootstrap ends the task (the arm has nothing to work with).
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
		if got := w.Journal.Records(taskFor(s))[2].Tool.Code; out.Code != arm.OutcomeFinal || got != code {
			t.Errorf("%s: code=%s recorded=%s", code, out.Code, got)
		}
	}
	for code, want := range map[arm.ToolCode]arm.TerminalOutcome{arm.ToolRouteFailed: arm.OutcomeFailed, arm.ToolRefused: arm.OutcomeToolRefused} {
		code := code
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {finalP()}}, -1, store, func(arm.ToolCall) arm.ToolResult { return arm.ToolResult{Code: code} }, nil)
		if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != want || w.Model.Paid != 0 {
			t.Errorf("bootstrap %s: %s paid=%d", code, out.Code, w.Model.Paid)
		}
	}
}

// The model may only use handles issued in this task (it can invent "h99").
func TestHandleMustHaveBeenIssued(t *testing.T) {
	for _, c := range []struct {
		args    string
		refused bool
	}{{`{"handle":"h1"}`, false}, {`{"handle":"h99"}`, true}} {
		s := spec(6, 0, 100, 1000, 100, true)
		w := newWorld(map[int][]arm.CallResult{1: {toolP("evidence", c.args)}, 3: {finalP()}}, -1, nil)
		out := run(t, w, s)
		rec := w.Journal.Records(taskFor(s))[2].Tool
		if out.Code != arm.OutcomeFinal || (rec.Code == arm.ToolRefused) != c.refused || len(w.Tools.Dispatched) != map[bool]int{false: 2, true: 1}[c.refused] {
			t.Errorf("%s: code=%s tool=%s dispatched=%d", c.args, out.Code, rec.Code, len(w.Tools.Dispatched))
		}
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
	}
	for _, c := range cases {
		w := newWorld(map[int][]arm.CallResult{1: {toolP("search", `{}`)}, 3: {c.answer}}, -1, nil)
		if out := run(t, w, spec(6, 0, 100, 1000, 100, true)); out.Code != c.code {
			t.Errorf("%s: %s", c.name, out.Code)
		}
	}
}

func TestStoreIdentityChangeIsDrift(t *testing.T) {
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

func TestEmptyProfileIsRejected(t *testing.T) {
	s := spec(6, 0, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	ex := arm.NewExecutor(arm.ExecConfig{Journal: w.Journal, Admission: w.Adm, Model: w.Model, Tools: w.Tools, SpecDigest: "d"})
	if _, err := ex.Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input()); err == nil || len(w.Tools.Dispatched) != 0 {
		t.Error("empty ProfileID accepted")
	}
}

// Resume after a crash: committed model decisions are not called again, committed tool
// results are reused, nothing is paid twice, and the result equals an uninterrupted run.
func TestCrashResume(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	ref := newWorld(baseScript(), -1, nil)
	want := run(t, ref, s)
	points := []struct {
		point string
		after int
	}{
		{"admission.after_admit", 0},      // admitted, model not yet called
		{"model.after_call", 0},           // paid, result not yet committed
		{"journal.commit_model_after", 0}, // model decision committed
		{"tools.after_dispatch", 1},       // tool dispatched, not yet committed
		{"journal.commit_tool_after", 1},  // tool result committed
	}
	for _, p := range points {
		w := newWorld(baseScript(), -1, &armtest.Crasher{Point: p.point, After: p.after})
		a := &armtest.ScriptedAgent{ArmSpec: s}
		if _, err := w.Executor("d").Run(ctx, a, taskFor(s), input()); !errors.Is(err, armtest.ErrCrash) {
			t.Errorf("%v: expected crash, got %v", p, err)
			continue
		}
		out, err := w.Executor("d").Run(ctx, a, taskFor(s), input())
		if err != nil || out.Code != arm.OutcomeFinal || string(out.Final.Answer) != string(want.Final.Answer) ||
			out.Decisions != want.Decisions || out.ToolCalls != want.ToolCalls || out.DeliveredBytes != want.DeliveredBytes {
			t.Errorf("%v: %+v %v", p, out, err)
		}
		if w.Model.Paid != ref.Model.Paid || len(w.Adm.Admitted) != len(ref.Adm.Admitted) {
			t.Errorf("%v: paid=%d admitted=%d", p, w.Model.Paid, len(w.Adm.Admitted))
		}
		if p.point == "journal.commit_tool_after" && len(w.Tools.Dispatched) != len(ref.Tools.Dispatched) {
			t.Errorf("%v: a committed tool result was dispatched again", p)
		}
	}
}

// --- static arm ---

func newStatic() (*arm.StaticArm, arm.ArmSpec) {
	s := arm.ArmSpec{ID: "static-x", Version: "1", Kind: arm.KindStatic, PolicyConfig: []byte("p"),
		Bootstrap: &arm.ToolSpec{Name: "pack", ArgsSchema: json.RawMessage(`{}`)},
		Limits:    arm.Limits{MaxDecisions: 1, MaxToolResultBytes: 100, MaxDeliveredBytes: 100, MaxBootstrapBytes: 100, MaxModelInputBytes: 100000}}
	return &arm.StaticArm{ArmSpec: s,
		Render: func(packed []byte, in arm.CaseInput) (arm.ModelRequest, error) {
			return arm.ModelRequest{Instructions: "static", Input: "Q:" + in.Question + "\n" + string(packed), Schema: []byte(`{}`)}, nil
		},
		Parse: func(p, _ []byte) (arm.Final, error) {
			var d struct {
				Answer string `json:"answer"`
			}
			if err := json.Unmarshal(p, &d); err != nil || d.Answer == "" {
				return arm.Final{}, errors.New("no answer")
			}
			return arm.Final{Answer: p}, nil
		}}, s
}

func TestStaticArm(t *testing.T) {
	for _, c := range []struct {
		payload string
		code    arm.TerminalOutcome
	}{{`{"answer":"a"}`, arm.OutcomeFinal}, {`{"nope":1}`, arm.OutcomeProtocolError}} {
		a, _ := newStatic()
		onePack := func(arm.ToolCall) arm.ToolResult { return okRes(item(1, "aaaa")) } // a static pack is one item
		w := armtest.NewWorld(map[int][]arm.CallResult{1: {pl(c.payload)}}, -1, store, onePack, nil)
		out, err := w.Executor("d").Run(ctx, a, arm.TaskKey{CaseID: "c1", Cell: "static-x"}, input())
		if err != nil || out.Code != c.code {
			t.Fatalf("%s: %v %v", c.payload, out.Code, err)
		}
		if c.code == arm.OutcomeFinal {
			req := w.Model.Requests[arm.AttemptRef{Task: arm.TaskKey{CaseID: "c1", Cell: "static-x"}, Step: 1}.ID()]
			if out.Decisions != 1 || out.ToolCalls != 1 || !strings.Contains(req.Input, "Q:what?") || !strings.Contains(req.Input, "\naaaa") {
				t.Errorf("static happy path: %+v request %q", out, req.Input)
			}
		}
	}
}

func TestStaticArmPackText(t *testing.T) {
	for _, c := range []struct {
		name   string
		obs    arm.ToolObservation
		packed string // what Render must receive; "" with stop for protocol_error
		stop   bool
	}{
		{"one item", arm.ToolObservation{Code: arm.ToolOK, Result: []byte("[h1] {\"a\":1}\n")}, `{"a":1}`, false},
		{"no hit", arm.ToolObservation{Code: arm.ToolNoHit}, "", false},
		{"two items", arm.ToolObservation{Code: arm.ToolOK, Result: []byte("[h1] a\n[h2] b\n")}, "", true},
		{"truncated", arm.ToolObservation{Code: arm.ToolTruncated, Result: []byte("[h1] a\n")}, "", true},
	} {
		a, _ := newStatic()
		var got []byte
		a.Render = func(packed []byte, _ arm.CaseInput) (arm.ModelRequest, error) {
			got = packed
			return arm.ModelRequest{Input: "x", Schema: []byte(`{}`)}, nil
		}
		st, _, err := a.Begin(input())
		if err != nil {
			t.Fatal(err)
		}
		_, d, err := a.Advance(st, c.obs)
		_, stopped := d.(arm.Stop)
		if err != nil || stopped != c.stop || string(got) != c.packed || (c.name == "no hit" && got != nil) {
			t.Errorf("%s: decision %T err %v packed %q", c.name, d, err, got)
		}
	}
}

func TestHandleTable(t *testing.T) {
	tb := arm.NewHandleTable()
	h1, _ := tb.Issue(item(1, "").Target)
	h2, _ := tb.Issue(arm.HandleTarget{Memory: &model.MemoryRef{Kind: model.RefBelief, ID: "b1", Revision: 2}})
	again, _ := tb.Issue(item(1, "").Target)
	if h1 != "h1" || h2 != "h2" || again != h1 {
		t.Fatalf("sequential/reuse: %q %q %q", h1, h2, again)
	}
	if _, err := tb.Issue(arm.HandleTarget{}); err == nil {
		t.Error("empty target issued")
	}
	if _, ok := tb.Resolve("h3"); ok {
		t.Error("handle that was never issued resolved")
	}
	if pv := tb.Preview([]arm.HandleTarget{item(9, "").Target, item(1, "").Target}); pv[0] != "h3" || pv[1] != "h1" {
		t.Errorf("preview %v", pv)
	}
}
