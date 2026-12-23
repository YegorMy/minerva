package static

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/answer/armadapter"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/retrieve"
	"github.com/YegorMy/minerva/experiments/g3/store"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/judgespec"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/runner"
)

var testCtx = context.Background()

type modelInput struct {
	Question string `json:"question"`
	QueryNow string `json:"query_now"`
	Context  struct {
		Items []retrieve.WireItem `json:"items"`
	} `json:"context"`
}

type fakeAnswer struct {
	t           *testing.T
	requests    []runner.Request
	unknown     bool
	badCitation bool
}

func (*fakeAnswer) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "gpt-6-luna", ModelRevision: "test", ReasoningEffort: "high", MaxOutputTokens: 16000, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "test/1"}
}
func (b *fakeAnswer) Generate(_ context.Context, r runner.Request) runner.Completion {
	b.requests = append(b.requests, r)
	if b.unknown {
		return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
	}
	var in modelInput
	if err := json.Unmarshal([]byte(r.Input), &in); err != nil {
		b.t.Fatal(err)
	}
	out := answer.Output{Abstained: true, Citations: []string{}}
	if len(in.Context.Items) > 0 {
		first := in.Context.Items[0]
		out = answer.Output{Answer: first.Text, Citations: []string{first.ID}}
	}
	if b.badCitation {
		out = answer.Output{Answer: "invented", Citations: []string{"c999"}}
	}
	payload, _ := json.Marshal(out)
	one := int64(1)
	return runner.Completion{Status: runner.StatusOK, Content: payload, Usage: runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one}}
}

// Each case is a separate product DB. Both cells use its same sources/beliefs/indexes;
// all adapters are in-process fakes, and beliefs stand in for the already-tested P2 path.
func fixtureCases(t *testing.T, n int) map[string][]Case {
	t.Helper()
	cells := map[string][]Case{Raw: {}, Hybrid: {}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("case-%d", i)
		text := id + " likes blue tea."
		src := g3fx.NewSource(t, []g3fx.Conv{{Ext: id, Msgs: []g3fx.Msg{{ID: "m", Role: "user", Text: text, Time: 1684549260}}}})
		span := src.Span("m")
		src.Remember(t, model.BeliefWrite{Statement: "PRIVATE-BELIEF " + text, RecordKind: model.RecordFact, Basis: model.BasisReported, Attribution: model.AttributionUser, Status: model.StatusActive, Evidence: []model.EvidenceRef{{Span: &span}}})
		scope := src.Scope("synthetic", ident.HashBytes([]byte(id)))
		q := lme.QuestionRow{Schema: lme.QuestionsSchema, CaseID: id, ContextIDs: scope.Conversations, Question: text, QuestionDate: lme.SessionTime{Normal: "2023-06-01T09:00:00Z", Basis: lme.TimeBasisQuery}}
		for _, cell := range []string{Raw, Hybrid} {
			b := src.Binding(scope)
			if cell == Hybrid {
				b.Extraction = store.ExtractionPin{ConfigID: "fake-luna", JobID: "job", ReportSHA: ident.HashBytes([]byte("report"))}
			}
			svc, err := store.Open(testCtx, b)
			if err != nil {
				t.Fatal(err)
			}
			_, key, _ := Policy(cell, 16384)
			index, err := store.Build(testCtx, svc, b, key)
			svc.Close()
			if err != nil {
				t.Fatal(err)
			}
			cells[cell] = append(cells[cell], Case{Question: q, Binding: b, Index: index})
		}
	}
	return cells
}

func bridgeConfig(t *testing.T, db *rundb.DB, cell string, be *fakeAnswer, capPico int64) armdb.Config {
	t.Helper()
	if _, err := db.EnsureRun(rundb.RunSpec{Scope: cell, Kind: "answer", PlanSHA: ident.HashBytes([]byte("test-plan-" + cell)), StageCapPico: capPico, CallsCap: 20, Billing: rundb.BillingMetered, MaxAttempts: 1, Retry: []string{"transport"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Lease(cell, "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	table, err := pricetable.Parse([]byte(fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},"reserve":{"pico_per_call":100,"applies_when":{"max_input_bytes":65536,"max_output_tokens":16000}}}]}`, model.RunnerProfileDigest(be.Profile()))))
	if err != nil {
		t.Fatal(err)
	}
	limits := armadapter.Limits
	return armdb.Config{DB: db, Scope: cell, Backend: be, Timeout: time.Second, ProfileID: model.RunnerProfileDigest(be.Profile()), Limits: limits, Price: table, ReserveBound: func(_ string, _ int, maxOut int) (int64, error) {
		if maxOut != limits.MaxOutputTokens {
			t.Errorf("reserve output cap differs: %d", maxOut)
		}
		return table.Reserve(be.Profile(), runner.Request{Limits: limits})
	}}
}
func openRun(t *testing.T, dir string) *rundb.DB {
	t.Helper()
	db, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestStaticCellsUseOwnStoresAndReplayThroughReadOnlyJudgeExport(t *testing.T) {
	cells := fixtureCases(t, 2)
	dir := t.TempDir()
	db := openRun(t, dir)
	refs := map[string]Reference{}
	for _, c := range cells[Raw] {
		refs[c.Question.CaseID] = Reference{Question: c.Question, Label: lme.PrivateRow{CaseID: c.Question.CaseID, QuestionType: judgespec.TypeSingleSessionUser, Answer: json.RawMessage(`"blue tea"`)}}
	}
	for _, cell := range []string{Raw, Hybrid} {
		be := &fakeAnswer{t: t}
		cfg := bridgeConfig(t, db, cell, be, 1000)
		parents, err := RunCell(testCtx, cfg, cell, 16384, cells[cell])
		if err != nil {
			t.Fatal(err)
		}
		if len(be.requests) != 2 {
			t.Fatalf("calls=%d", len(be.requests))
		}
		for i, r := range be.requests {
			var in modelInput
			if err = json.Unmarshal([]byte(r.Input), &in); err != nil {
				t.Fatal(err)
			}
			if in.QueryNow != cells[cell][i].Question.QuestionDate.Normal || !strings.Contains(r.Instructions, lme.FramingText) {
				t.Fatal("LME clock/framing missing")
			}
			if strings.Contains(r.Input, "PRIVATE-BELIEF") || strings.Contains(r.Input, fmt.Sprintf("case-%d", 1-i)) || len(in.Context.Items) == 0 {
				t.Fatalf("wrong per-case pack: %s", r.Input)
			}
		}
		before, err := db.Exposure(cell)
		if err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		db = openRun(t, dir)
		cfg = bridgeConfig(t, db, cell, be, 1000)
		if _, err = RunCell(testCtx, cfg, cell, 16384, cells[cell]); err != nil {
			t.Fatal(err)
		}
		after, err := db.Exposure(cell)
		if err != nil || !reflect.DeepEqual(before, after) || len(be.requests) != 2 {
			t.Fatalf("replay paid: %+v -> %+v calls=%d err=%v", before, after, len(be.requests), err)
		}
		if _, err = RunCell(testCtx, cfg, cell, 16385, cells[cell]); !errors.Is(err, arm.ErrDrift) || len(be.requests) != 2 {
			t.Fatalf("changed packing was reused or paid: %v", err)
		}
		ro, err := rundb.OpenReadOnly(dir)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := PrepareJudges(ro, cell, parents, refs, []byte("synthetic-seed"))
		ro.Close()
		if err != nil || len(rows) != 2 {
			t.Fatalf("judge export: %v rows=%d", err, len(rows))
		}
		for _, r := range rows {
			if r.Outcome != string(arm.OutcomeFinal) || r.Request == nil || strings.Contains(r.Request.Input, "c001") {
				t.Fatalf("judge row: %+v", r)
			}
		}
	}
}

func TestCellBudgetSpansCasesAndUnknownIsNeverResent(t *testing.T) {
	cases := fixtureCases(t, 2)[Raw]
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			db := openRun(t, t.TempDir())
			be := &fakeAnswer{t: t, unknown: unknown}
			cfg := bridgeConfig(t, db, Raw, be, 100)
			parents, err := RunCell(testCtx, cfg, Raw, 16384, cases)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := armdb.Export(db, Raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || rows[1].Outcome != arm.OutcomeBudgetBlocked || len(be.requests) != 1 {
				t.Fatalf("cap reset per case: %+v calls=%d", rows, len(be.requests))
			}
			exp, err := db.Exposure(Raw)
			if err != nil {
				t.Fatal(err)
			}
			if unknown && (exp.UnknownReservePico != 100 || rows[0].Outcome != arm.OutcomeUnknown) {
				t.Fatalf("unknown reserve released: %+v", exp)
			}
			if _, err = RunCell(testCtx, cfg, Raw, 16384, cases); err != nil || len(be.requests) != 1 {
				t.Fatalf("repeat call: %v calls=%d", err, len(be.requests))
			}
			// A sealed but unrun case remains in the denominator, alongside non-final rows.
			br, err := armdb.NewBridge(cfg)
			if err != nil {
				t.Fatal(err)
			}
			missing := armdb.ParentSpec{Task: arm.TaskKey{CaseID: "not-run", Cell: Raw}, QID: "not-run"}
			if err = br.Seal([]armdb.ParentSpec{missing}); err != nil {
				t.Fatal(err)
			}
			parents = append(parents, missing)
			refs := map[string]Reference{cases[0].Question.CaseID: {Question: cases[0].Question, Label: lme.PrivateRow{CaseID: cases[0].Question.CaseID, QuestionType: judgespec.TypeSingleSessionUser, Answer: json.RawMessage(`"tea"`)}}}
			judged, err := PrepareJudges(db, Raw, parents, refs, []byte("seed"))
			if err != nil {
				t.Fatal(err)
			}
			if len(judged) != 3 || judged[1].Request != nil || judged[2].Request != nil || judged[2].Outcome != "unrun" {
				t.Fatalf("lost denominator: %+v", judged)
			}
			if unknown && judged[0].Request != nil {
				t.Fatal("unknown sent to judge")
			}
		})
	}
}

func TestOversizeRefusesBeforeReserveAndEmptyPackHasNoInventedCitation(t *testing.T) {
	cases := fixtureCases(t, 1)[Raw]
	for _, mode := range []string{"oversize", "empty", "bad-citation"} {
		t.Run(mode, func(t *testing.T) {
			db := openRun(t, t.TempDir())
			be := &fakeAnswer{t: t, badCitation: mode == "bad-citation"}
			cfg := bridgeConfig(t, db, Raw, be, 1000)
			capBytes := 16384
			if mode == "oversize" {
				cfg.Limits.MaxInputBytes = answer.FramingBytes + 1
			}
			if mode != "oversize" {
				capBytes = 12
			}
			_, err := RunCell(testCtx, cfg, Raw, capBytes, cases)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := armdb.Export(db, Raw)
			if err != nil {
				t.Fatal(err)
			}
			want := arm.OutcomeProtocolError
			if mode == "empty" {
				want = arm.OutcomeFinal
			}
			if len(rows) != 1 || rows[0].Outcome != want {
				t.Fatalf("%s: %+v", mode, rows)
			}
			if mode == "oversize" {
				exp, _ := db.Exposure(Raw)
				if len(be.requests) != 0 || exp.Total() != 0 {
					t.Fatal("oversize reserved/paid")
				}
			}
		})
	}
}

// A busy local embedding service is retryable infrastructure, not a permanent score.
type onceUnavailable struct {
	embed.Embedder
	failed bool
}

func (e *onceUnavailable) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	if kind == embed.KindQuery && !e.failed {
		e.failed = true
		return nil, model.Usage{}, errors.New("synthetic busy embedder")
	}
	return e.Embedder.Embed(ctx, kind, texts)
}
func TestRetrievalFailureResumesWithoutLosingTheCase(t *testing.T) {
	cases := fixtureCases(t, 1)[Raw]
	cases[0].Binding.Embedder = &onceUnavailable{Embedder: cases[0].Binding.Embedder}
	db := openRun(t, t.TempDir())
	be := &fakeAnswer{t: t}
	cfg := bridgeConfig(t, db, Raw, be, 1000)
	parents, err := RunCell(testCtx, cfg, Raw, 16384, cases)
	if err == nil || len(parents) != 1 || len(be.requests) != 0 {
		t.Fatalf("retrieval failure became terminal: err=%v parents=%d calls=%d", err, len(parents), len(be.requests))
	}
	rows, err := armdb.Export(db, Raw)
	if err != nil || len(rows) != 0 {
		t.Fatalf("failed retrieval finalized: %+v %v", rows, err)
	}
	if _, err = RunCell(testCtx, cfg, Raw, 16384, cases); err != nil {
		t.Fatal(err)
	}
	rows, err = armdb.Export(db, Raw)
	calls, cerr := db.Calls(Raw)
	if err != nil || cerr != nil || len(rows) != 1 || rows[0].Outcome != arm.OutcomeFinal || len(be.requests) != 1 || calls != 1 {
		t.Fatalf("recovery: %+v calls=%d backend=%d err=%v", rows, calls, len(be.requests), err)
	}
}
