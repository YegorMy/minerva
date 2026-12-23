package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/answer/armadapter"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/store"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/agent"
	"github.com/YegorMy/minerva/experiments/longmemeval/judgespec"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

var testCtx = context.Background()

// Owner's limits for the agent cells: 6 decisions, 16 KB per result, 48 KB in total.
var caps = agent.Caps{Decisions: 6, ResultBytes: 16 << 10, TotalBytes: 48 << 10}

// ---- scripted backend: records what it was sent ----

type backend struct {
	mu     sync.Mutex
	script []string
	inputs []string
	instr  string
}

func (b *backend) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "m", MaxOutputTokens: answer.MaxOutputTokens, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "t/1"}
}

func (b *backend) Generate(_ context.Context, r runner.Request) runner.Completion {
	b.mu.Lock()
	defer b.mu.Unlock()
	i := len(b.inputs)
	b.inputs, b.instr = append(b.inputs, r.Input), r.Instructions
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

// ---- one synthetic case: a source with one fact and one belief resting on it ----

const text = "case-0 likes blue tea."

func fixture(t *testing.T, cell string) static.Case {
	t.Helper()
	src := g3fx.NewSource(t, []g3fx.Conv{{Ext: "case-0", Msgs: []g3fx.Msg{{ID: "m", Role: "user", Text: text, Time: 1684549260}}}})
	span := src.Span("m")
	src.Remember(t, model.BeliefWrite{Statement: "BELIEF " + text, RecordKind: model.RecordFact, Basis: model.BasisReported, Attribution: model.AttributionUser,
		Status: model.StatusActive, Evidence: []model.EvidenceRef{{Span: &span}}})
	scope := src.Scope("synthetic", ident.HashBytes([]byte("case-0")))
	b, key := src.Binding(scope), store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
	if cell == agent.Drill {
		b.Extraction = store.ExtractionPin{ConfigID: "fake-luna", JobID: "job", ReportSHA: ident.HashBytes([]byte("report"))}
		key = store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}
	}
	svc, err := store.Open(testCtx, b)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	index, err := store.Build(testCtx, svc, b, key)
	if err != nil {
		t.Fatal(err)
	}
	q := lme.QuestionRow{Schema: lme.QuestionsSchema, CaseID: "case-0", ContextIDs: scope.Conversations, Question: text,
		QuestionDate: lme.SessionTime{Normal: "2023-06-01T09:00:00Z", Basis: lme.TimeBasisQuery}}
	return static.Case{Question: q, Binding: b, Index: index}
}

// ---- harness ----

type result struct {
	be      *backend
	db      *rundb.DB
	scope   string
	c       static.Case
	parents []armdb.ParentSpec
	err     error
}

func run(t *testing.T, cell string, lim agent.Caps, maxInput int, script ...string) result {
	t.Helper()
	be := &backend{script: script}
	db, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.EnsureRun(rundb.RunSpec{Scope: cell, Kind: "answer", PlanSHA: ident.HashBytes([]byte("plan")),
		StageCapPico: 1_000_000_000_000, CallsCap: 50, Billing: rundb.BillingMetered,
		MaxAttempts: 2, Retry: []string{"transport"}, Extra: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(cell, "test", time.Hour, time.Now()); err != nil {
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
	cfg := armdb.Config{DB: db, Scope: cell, Backend: be, Timeout: 5 * time.Second, ProfileID: "p", Price: price, Limits: limits, Now: time.Now,
		ReserveBound: func(string, int, int) (int64, error) { return 1000, nil }}
	c := fixture(t, cell)
	parents, err := agent.Run(testCtx, cfg, cell, lim, []static.Case{c})
	return result{be, db, cell, c, parents, err}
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

// judge prepares the LME judge request of the parent the way the dev runner does.
func (r result) judge(t *testing.T) static.JudgeRow {
	t.Helper()
	ref := static.Reference{Question: r.c.Question, Label: lme.PrivateRow{CaseID: r.c.Question.CaseID,
		QuestionType: judgespec.TypeSingleSessionUser, Answer: json.RawMessage(`"blue tea"`)}}
	rows, err := static.PrepareJudges(r.db, r.scope, r.parents, map[string]static.Reference{r.c.Question.CaseID: ref}, []byte("seed"))
	if err != nil || len(rows) != 1 {
		t.Fatalf("judge prep: %v %v", rows, err)
	}
	return rows[0]
}

func TestDrillFinalIsTheG3EnvelopeAndReachesTheJudge(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, act("evidence", "", "h1"), final("blue tea", "h2"))
	rec := r.record(t)
	if rec.Outcome != arm.OutcomeFinal || len(r.be.inputs) != 2 {
		t.Fatalf("outcome %s, %d calls", rec.Outcome, len(r.be.inputs))
	}
	out, perr := answer.ParseOutput(rec.Envelope)
	if perr != nil || out.Answer != "blue tea" || len(out.Citations) != 1 || out.Citations[0] != "h2" {
		t.Fatalf("envelope %s: %v", rec.Envelope, perr)
	}
	if out.AnswerSHA() != ident.HashBytes(rec.Envelope) {
		t.Error("envelope is not the canonical G3 form")
	}
	if row := r.judge(t); row.Outcome != string(arm.OutcomeFinal) || row.Request == nil {
		t.Errorf("judge row %+v", row)
	}
	// Scoring parity with the static cells: the pinned time framing and the question date.
	if !strings.Contains(r.be.instr, lme.FramingText) || !strings.Contains(r.be.inputs[0], "Question date: 2023-06-01T09:00:00Z") {
		t.Errorf("framing or question date missing:\n%s\n%s", r.be.instr, r.be.inputs[0])
	}
	if !strings.Contains(r.be.inputs[1], "[h1] belief") || !strings.Contains(r.be.inputs[1], "[h2] (user, 2023-05-20T") {
		t.Errorf("second input:\n%s", r.be.inputs[1])
	}
}

func TestNonFinalParentsStayInTheDenominatorAtZero(t *testing.T) {
	c2 := caps
	c2.Decisions = 2
	for name, r := range map[string]result{
		"undelivered citation": run(t, agent.Drill, caps, 0, final("tea", "h9")),
		"step limit":           run(t, agent.Drill, c2, 0, act("search_evidence", "tea", ""), act("search_evidence", "tea", "")),
	} {
		want := arm.OutcomeProtocolError
		if name == "step limit" {
			want = arm.OutcomeStepLimit
		}
		if row := r.judge(t); row.Outcome != string(want) || row.Request != nil {
			t.Errorf("%s: judge row %+v, want outcome %s without a request", name, row, want)
		}
	}
}

func TestInventedHandleIsRefusedAndTheLoopContinues(t *testing.T) {
	r := run(t, agent.Drill, caps, 0, act("evidence", "", "h99"), final("blue tea", "h1"))
	if got := r.record(t); got.Outcome != arm.OutcomeFinal || !strings.Contains(r.be.inputs[1], "Result of evidence (refused)") {
		t.Errorf("outcome %s:\n%s", got.Outcome, r.be.inputs[1])
	}
}

func TestRawCellHasOnlySearch(t *testing.T) {
	r := run(t, agent.Raw, caps, 0, act("search_evidence", "tea", ""), final("blue tea", "h1"))
	if got := r.record(t); got.Outcome != arm.OutcomeFinal || strings.Contains(r.be.inputs[0], "belief") {
		t.Errorf("outcome %s; first input:\n%s", got.Outcome, r.be.inputs[0])
	}
	r = run(t, agent.Raw, caps, 0, act("recall", "tea", ""))
	if got := r.record(t); got.Outcome != arm.OutcomeProtocolError {
		t.Errorf("recall in the raw cell: %s", got.Outcome)
	}
}

func TestGrowingHistoryStopsBeforeTheCallThatWouldBeTooLarge(t *testing.T) {
	loop := []string{act("search_evidence", "tea", ""), act("search_evidence", "tea", ""), act("search_evidence", "tea", ""),
		act("search_evidence", "tea", ""), act("search_evidence", "tea", ""), final("tea", "h1")}
	probe := run(t, agent.Raw, caps, 0, loop...)
	probe.record(t)
	// The executor counts instructions + input + schema; allow the first four requests, not the fifth.
	total := func(i int) int { return len(probe.be.instr) + len(probe.be.inputs[i]) + len(agent.Schema) }
	limit := (total(3)+total(4))/2 + answer.FramingBytes
	r := run(t, agent.Raw, caps, limit, loop...)
	if got := r.record(t); got.Outcome != arm.OutcomeProtocolError || len(r.be.inputs) != 4 {
		t.Errorf("outcome %s after %d calls (limit %d)", got.Outcome, len(r.be.inputs), limit)
	}
}

// Both cells start with the retrieval of the question, under one byte cap that counts in the total.
func TestBothCellsStartWithAMatchedBootstrapCountedInTheTotal(t *testing.T) {
	for cell, name := range map[string]string{agent.Drill: "recall_start", agent.Raw: "search_start"} {
		probe := run(t, cell, caps, 0, final("blue tea", "h1"))
		first, _, ok := strings.Cut(probe.be.inputs[0], "Result of "+name+" (ok):\n")
		bootstrap := strings.TrimPrefix(probe.be.inputs[0], first)
		bootstrap = strings.TrimPrefix(bootstrap, "Result of "+name+" (ok):\n")
		if !ok || len(bootstrap) == 0 || len(bootstrap) > caps.ResultBytes {
			t.Fatalf("%s: first request lacks a bootstrap result within the cap:\n%s", cell, probe.be.inputs[0])
		}
		// A total that the bootstrap alone fills leaves nothing for the next tool result.
		tight := agent.Caps{Decisions: 6, ResultBytes: len(bootstrap), TotalBytes: len(bootstrap)}
		r := run(t, cell, tight, 0, act("search_evidence", "tea", ""), final("blue tea", "h1"))
		if got := r.record(t); got.Outcome != arm.OutcomeFinal || !strings.Contains(r.be.inputs[1], "Result of search_evidence (truncated)") ||
			strings.Contains(strings.SplitN(r.be.inputs[1], "Result of search_evidence", 2)[1], "[h") {
			t.Errorf("%s: the bootstrap did not count toward the total:\n%s", cell, r.be.inputs[1])
		}
	}
}
