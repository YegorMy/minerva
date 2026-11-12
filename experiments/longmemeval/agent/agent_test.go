package agent_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/answer/armadapter"
	"aluna/minerva/experiments/longmemeval/agent"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// ---- fake product service: two beliefs (b1 can drill down to two quotes), one raw hit ----

type fakeSvc struct{ recallErr error }

func span(n int) model.SpanRef {
	return model.SpanRef{EventID: fmt.Sprintf("e%d", n), Revision: 1, Start: 0, End: 5}
}
func belief(id string) model.MemoryRef {
	return model.MemoryRef{Kind: model.RefBelief, ID: id, Revision: 1}
}

func (f fakeSvc) Recall(context.Context, model.Auth, model.RecallRequest) (model.RecallResult, error) {
	return model.RecallResult{Status: "matches", Items: []model.RecallItem{
		{Ref: belief("b1"), Text: "likes tea", Status: "active", CanDrillDown: true},
		{Ref: belief("b2"), Text: "has a dog", Status: "active"}}}, f.recallErr
}

func (fakeSvc) Evidence(_ context.Context, _ model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error) {
	if req.Ref.ID != "b1" {
		return model.EvidenceResult{Ref: req.Ref}, nil
	}
	s1, s2 := span(1), span(2)
	return model.EvidenceResult{Ref: req.Ref, Items: []model.EvidenceItem{
		{Span: &s1, Quote: "I drink tea", Actor: "user"}, {Span: &s2, Quote: "tea every day", Actor: "user"}}}, nil
}

func (fakeSvc) SearchEvidence(context.Context, model.Auth, model.SearchEvidenceRequest) (model.SearchEvidenceResult, error) {
	return model.SearchEvidenceResult{Status: "matches", Hits: []model.EvidenceHit{{Spans: []model.SpanRef{span(9)}}}}, nil
}

func (fakeSvc) OpenSpan(_ context.Context, _ model.Auth, ref model.SpanRef) (model.SpanQuote, error) {
	return model.SpanQuote{Ref: ref, Text: "raw quote", Role: "user"}, nil
}

// ---- scripted backend: records the inputs it was sent ----

type backend struct {
	mu     sync.Mutex
	script []string
	inputs []string
	instr  int // length of the instructions sent
}

func (b *backend) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", MaxOutputTokens: answer.MaxOutputTokens, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "t/1"}
}

func (b *backend) Generate(_ context.Context, r runner.Request) runner.Completion {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := len(b.inputs)
	b.inputs = append(b.inputs, r.Input)
	b.instr = len(r.Instructions)
	one := int64(1)
	u := runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one}
	if i >= len(b.script) {
		return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeTransport, Usage: u}
	}
	return runner.Completion{Status: runner.StatusOK, Content: []byte(b.script[i]), Usage: u}
}

func act(action, query, handle string) string {
	return fmt.Sprintf(`{"action":%q,"query":%q,"handle":%q,"answer":"","abstained":false,"citations":[]}`, action, query, handle)
}

func final(answer string, cited ...string) string {
	c := "[]"
	if len(cited) > 0 {
		c = `["` + strings.Join(cited, `","`) + `"]`
	}
	return fmt.Sprintf(`{"action":"final","query":"","handle":"","answer":%q,"abstained":false,"citations":%s}`, answer, c)
}

// ---- harness ----

type result struct {
	be      *backend
	db      *rundb.DB
	scope   string
	parents []armdb.ParentSpec
	err     error
}

var caps = agent.Caps{Decisions: 6, ResultBytes: 16 << 10, TotalBytes: 48 << 10}

func run(t *testing.T, cell string, c agent.Caps, maxInput int, svc agent.Service, script ...string) result {
	t.Helper()
	be := &backend{script: script}
	scope := "agent-" + cell
	db, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.EnsureRun(rundb.RunSpec{Scope: scope, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		AllocationID: "alloc-1", StageCapPico: 1_000_000_000_000, CallsCap: 50, Billing: rundb.BillingMetered,
		MaxAttempts: 2, Retry: []string{"transport"}, Extra: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(scope, "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	price, err := pricetable.Parse([]byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates",`+
		`"rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},`+
		`"reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}]}`, model.RunnerProfileDigest(be.Profile()))))
	if err != nil {
		t.Fatal(err)
	}
	limits := armadapter.Limits
	if maxInput > 0 {
		limits.MaxInputBytes = maxInput
	}
	cfg := armdb.Config{DB: db, Scope: scope, Backend: be, Timeout: 5 * time.Second, ProfileID: "p", Price: price, Limits: limits, Now: time.Now,
		ReserveBound: func(string, int, int) (int64, error) { return 1000, nil }}
	cs := []agent.Case{{CaseID: "c1", Question: "what does she drink?", QueryNow: "2026-01-01", StorePin: "store-1", Svc: svc, SpaceID: "sp"}}
	parents, err := agent.Run(context.Background(), cfg, cell, c, cs)
	return result{be, db, scope, parents, err}
}

func (r result) record(t *testing.T) armdb.AnswerRecord {
	t.Helper()
	if r.err != nil {
		t.Fatal(r.err)
	}
	recs, err := armdb.Export(r.db, r.scope)
	if err != nil || len(recs) != 1 {
		t.Fatalf("export: %v %v", recs, err)
	}
	return recs[0]
}

func TestDrillFinalIsThePlainG3Envelope(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, fakeSvc{}, act("evidence", "", "h1"), final("tea", "h3"))
	rec := r.record(t)
	if rec.Outcome != arm.OutcomeFinal || len(r.be.inputs) != 2 {
		t.Fatalf("outcome %s, %d calls", rec.Outcome, len(r.be.inputs))
	}
	out, perr := answer.ParseOutput(rec.Envelope) // what the LME judge preparation does
	if perr != nil || out.Answer != "tea" || len(out.Citations) != 1 || out.Citations[0] != "h3" {
		t.Fatalf("envelope %s: %v", rec.Envelope, perr)
	}
	if out.AnswerSHA() != ident.HashBytes(rec.Envelope) {
		t.Error("envelope is not the canonical G3 form")
	}
	for _, want := range []string{"Question date: 2026-01-01", "[h1] belief (active", "[can drill down]", "[h3] (user, undated) I drink tea"} {
		if !strings.Contains(r.be.inputs[1], want) {
			t.Errorf("second input lacks %q:\n%s", want, r.be.inputs[1])
		}
	}
}

func TestCitationOfAnUndeliveredHandleIsProtocolError(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, fakeSvc{}, final("tea", "h9"))
	if got := r.record(t); got.Outcome != arm.OutcomeProtocolError || len(got.Envelope) != 0 {
		t.Errorf("outcome %s", got.Outcome)
	}
}

func TestInventedHandleIsRefusedAndTheLoopContinues(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, fakeSvc{}, act("evidence", "", "h99"), final("dog", "h2"))
	if got := r.record(t); got.Outcome != arm.OutcomeFinal || !strings.Contains(r.be.inputs[1], "Result of evidence (refused)") {
		t.Errorf("outcome %s:\n%s", got.Outcome, r.be.inputs[1])
	}
}

func TestSpanHandleCannotBeDrilledAndEmptyEvidenceIsUnavailable(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, fakeSvc{}, act("evidence", "", "h2"), act("search_evidence", "tea", ""), act("evidence", "", "h3"), final("x", "h1"))
	if got := r.record(t); got.Outcome != arm.OutcomeFinal {
		t.Fatalf("outcome %s", got.Outcome)
	}
	// h2 is belief b2 (no evidence): unavailable; h3 is the raw span from the search: refused.
	if in := r.be.inputs[2]; !strings.Contains(in, "Result of evidence (unavailable)") {
		t.Errorf("belief without evidence:\n%s", in)
	}
	if in := r.be.inputs[3]; !strings.Contains(in, "Result of evidence (refused)") {
		t.Errorf("span handle:\n%s", in)
	}
}

func TestToolChosenOnTheLastDecisionIsStepLimit(t *testing.T) {
	c := caps
	c.Decisions = 2
	r := run(t, agent.Drill, c, 0, fakeSvc{}, act("search_evidence", "tea", ""), act("search_evidence", "tea", ""))
	if got := r.record(t); got.Outcome != arm.OutcomeStepLimit || len(r.be.inputs) != 2 {
		t.Errorf("outcome %s, %d calls", got.Outcome, len(r.be.inputs))
	}
}

func TestRawCellHasOnlySearch(t *testing.T) {
	r := run(t, agent.Raw, caps, 0, fakeSvc{}, act("search_evidence", "tea", ""), final("tea", "h1"))
	if got := r.record(t); got.Outcome != arm.OutcomeFinal || strings.Contains(r.be.inputs[0], "recall") {
		t.Errorf("outcome %s; first input:\n%s", got.Outcome, r.be.inputs[0])
	}
	r = run(t, agent.Raw, caps, 0, fakeSvc{}, act("recall", "tea", ""))
	if got := r.record(t); got.Outcome != arm.OutcomeProtocolError {
		t.Errorf("recall in the raw cell: %s", got.Outcome)
	}
}

func TestGrowingHistoryStopsBeforeTheCallThatWouldBeTooLarge(t *testing.T) {
	loop := []string{act("search_evidence", "tea", ""), act("search_evidence", "tea", ""), act("search_evidence", "tea", ""),
		act("search_evidence", "tea", ""), act("search_evidence", "tea", ""), final("tea", "h1")}
	probe := run(t, agent.Raw, caps, 0, fakeSvc{}, loop...)
	probe.record(t)
	// The executor counts instructions + input + schema; allow the first four requests, not the fifth.
	total := func(i int) int { return probe.be.instr + len(probe.be.inputs[i]) + len(agent.Schema) }
	limit := (total(3)+total(4))/2 + answer.FramingBytes
	r := run(t, agent.Raw, caps, limit, fakeSvc{}, loop...)
	got := r.record(t)
	if got.Outcome != arm.OutcomeProtocolError || len(r.be.inputs) != 4 {
		t.Errorf("outcome %s after %d calls (limit %d)", got.Outcome, len(r.be.inputs), limit)
	}
}

func TestInfrastructureErrorStopsTheRunWithoutAnOutcome(t *testing.T) {
	boom := errors.New("embedder down")
	r := run(t, agent.Drill, caps, 0, fakeSvc{recallErr: boom}, final("x", "h1"))
	if !errors.Is(r.err, boom) {
		t.Fatalf("run error %v", r.err)
	}
	if recs, _ := armdb.Export(r.db, r.scope); len(recs) != 0 || len(r.be.inputs) != 0 {
		t.Errorf("a failed bootstrap must leave the parent unfinalized without a model call: %v, %d calls", recs, len(r.be.inputs))
	}
}
