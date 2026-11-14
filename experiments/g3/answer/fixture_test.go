package answer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

const sentinel = "GOLD-SENTINEL-answer"

func cellName(k store.CellKey) string {
	if k.Arm == store.ArmRaw {
		return "raw"
	}
	return string(k.Arm) + "-" + string(k.Extractor)
}

func testProfile() runner.Profile {
	return runner.Profile{Kind: "openai-compatible", BaseURL: "http://127.0.0.1:1/v1", Model: "fake-luna", ModelRevision: "r1", MaxOutputTokens: 16000,
		JSONSchemaMode: runner.SchemaModeNative, ReasoningEffort: "high", AdapterVersion: "fake/1"}
}

// reserveFile builds an AnswerReserve price-table/1 document for the profile.
func reserveFile(t testing.TB, p runner.Profile, maxIn, maxOutTok, pico int64) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"version": "price-table/1", "entries": []any{map[string]any{
		"runner_profile_id": model.RunnerProfileDigest(p), "mode": "rates",
		"rates":   map[string]any{"input": 100_000_000_000, "output": 400_000_000_000, "cache_read": 100_000_000_000, "cache_write": 100_000_000_000},
		"reserve": map[string]any{"pico_per_call": pico, "applies_when": map[string]any{"max_input_bytes": maxIn, "max_output_tokens": maxOutTok}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const goodReserve = 14_000_000_000 // worst case of 69632 in + 16000 out tokens at the fixture rates is 13.36e9

type fx struct {
	dir     string
	in      answer.PlanInput
	qs      []question.Question
	cells   []store.CellKey
	profile runner.Profile
}

type fxOpts struct {
	cells    []store.CellKey
	nq       int
	capPico  int64
	callsCap int
	ledger   string
	failTask string // retrieval failure for this task
	bigTask  string // payload too large for a full input
	same     bool   // identical payloads in every cell
	noLedger bool   // no aggregate ledger path
	full     bool   // all five cal cells, not a smoke plan
}

func newFx(t testing.TB, o fxOpts) *fx {
	t.Helper()
	if o.full {
		o.cells = store.CalCells()
	}
	if o.ledger == "" && !o.noLedger {
		o.ledger = filepath.Join(t.TempDir(), "ledger.jsonl")
	}
	if o.cells == nil {
		o.cells = []store.CellKey{{Arm: store.ArmRaw, Extractor: store.ExtNone}, {Arm: store.ArmMemory, Extractor: store.ExtTerra}}
	}
	if o.nq == 0 {
		o.nq = 3
	}
	if o.capPico == 0 {
		o.capPico = answer.DefaultStageCapPico
	}
	if o.callsCap == 0 {
		o.callsCap = 470
	}
	split := "partial-test" // a synthetic partial schedule is not a production split
	if o.full {
		split = "cal"
	}
	f := &fx{dir: t.TempDir(), cells: o.cells, profile: testProfile()}
	pol := retrieve.DefaultH1()
	bigPol := pol
	bigPol.ContextCapBytes = 200 << 10
	var cellIn []answer.CellInput
	for _, c := range o.cells {
		cellIn = append(cellIn, answer.CellInput{Cell: c, StoreID: ident.HashBytes([]byte("store-" + cellName(c)))})
	}
	for i := 0; i < o.nq; i++ {
		f.qs = append(f.qs, question.Question{ID: question.OpaqueID(fmt.Sprintf("q%03d", i+1)), Query: fmt.Sprintf("Что сказал владелец про тему номер %d?", i+1)})
	}
	for _, c := range cellIn {
		for _, q := range f.qs {
			id := answer.TaskIDFor(cellName(c.Cell), string(q.ID))
			rec := retrieve.RetrievalRecord{TaskID: id, Question: q.ID, QuerySHA: ident.HashBytes([]byte(q.Query)), PolicyID: pol.ID(), StoreID: c.StoreID}
			if id == o.failTask {
				if err := retrieve.SaveFailure(f.dir, retrieve.RetrievalFailure{TaskID: id, Question: q.ID, QuerySHA: rec.QuerySHA, PolicyID: rec.PolicyID, StoreID: rec.StoreID, Code: ident.CodeRetrievalFailed, Route: "search"}); err != nil {
					t.Fatal(err)
				}
				continue
			}
			text := "synthetic fact for " + string(q.ID)
			if id == o.bigTask {
				text = strings.Repeat("я", 40<<10)
			}
			cand := retrieve.Candidates{Raw: []retrieve.RawItem{{Span: model.SpanRef{EventID: "evt_" + string(q.ID), Revision: 1, End: len(text)}, Text: text, Role: "user"}}}
			if c.Cell.Arm != store.ArmRaw {
				cand.Memory = []retrieve.MemoryItem{{Ref: model.MemoryRef{Kind: "belief", ID: "mem_" + string(q.ID), Revision: 1}, Text: "belief about " + string(q.ID), Status: "active", Basis: model.BasisReported, Attribution: model.AttributionUser}}
			}
			if o.same {
				cand.Memory = nil
			}
			p := pol
			if id == o.bigTask {
				p = bigPol
			}
			pc, err := retrieve.Pack(p, cand)
			if err != nil {
				t.Fatal(err)
			}
			if err := retrieve.SaveRecord(f.dir, pc, rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.in = answer.PlanInput{
		Suite:     question.SuitePin{Split: split, DataFreezeSHA: ident.HashBytes([]byte("df")), SuiteSHA: ident.HashBytes([]byte("su")), ChainSHA: ident.HashBytes([]byte("ch")), ScopeSHA: ident.HashBytes([]byte("sc")), Denominator: o.nq},
		Questions: f.qs, Cells: cellIn, PolicyID: pol.ID(), Profile: f.profile, ProfileBytes: []byte(`{"fake":"luna-high-profile"}`),
		Reserve: reserveFile(t, f.profile, 65536+answer.FramingBytes, 16000, goodReserve),
		Budget:  answer.BudgetInput{Scope: answer.DefaultBudgetScope, Stage: answer.DefaultStage, StageCapPico: o.capPico, CallsCap: o.callsCap, Billing: "metered", LedgerPath: o.ledger, TotalCapPico: 40_000_000_000_000},
		Attempts: func() answer.AttemptPolicy {
			p := answer.DefaultAttemptPolicy()
			p.Backoff = nil
			return p
		}(),
		CodeSHA: ident.HashBytes([]byte("code-v1")),
		Now:     func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) },
	}
	return f
}

func (f *fx) opts() answer.RunOptions {
	return answer.RunOptions{Suite: f.in.Suite, LedgerPath: f.in.Budget.LedgerPath, Questions: f.qs, ProfileBytes: f.in.ProfileBytes, Reserve: f.in.Reserve, CodeSHA: f.in.CodeSHA, Owner: "test",
		Now: f.in.Now, Sleep: func(time.Duration) {}}
}

func (f *fx) seal(t testing.TB) answer.AnswerPlan {
	t.Helper()
	p, err := answer.Seal(context.Background(), f.dir, f.in)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return p
}

// fake is the fake generator: it never leaves the process.
type fake struct {
	mu       sync.Mutex
	profile  runner.Profile
	calls    int
	byInput  map[string]int
	inputs   []string
	cur, max int
	respond  func(req runner.Request, n int) runner.Completion // n = call number for this input, from 1
	hold     time.Duration
}

func newFake(p runner.Profile) *fake { return &fake{profile: p, byInput: map[string]int{}} }

func (b *fake) Profile() runner.Profile { return b.profile }

func okJSON(a string, abstained bool, cites ...string) []byte {
	if cites == nil {
		cites = []string{}
	}
	out, _ := json.Marshal(map[string]any{"answer": a, "abstained": abstained, "citations": cites})
	return out
}

func usage() runner.Usage {
	one, in, out := int64(1), int64(1200), int64(80)
	return runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &in, OutputTokens: &out}
}

func (b *fake) Generate(ctx context.Context, req runner.Request) runner.Completion {
	b.mu.Lock()
	b.calls++
	b.byInput[req.Input]++
	n := b.byInput[req.Input]
	b.inputs = append(b.inputs, req.Input)
	b.cur++
	if b.cur > b.max {
		b.max = b.cur
	}
	hold, respond := b.hold, b.respond
	b.mu.Unlock()
	defer func() { b.mu.Lock(); b.cur--; b.mu.Unlock() }()
	if hold > 0 {
		select {
		case <-time.After(hold):
		case <-ctx.Done():
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1}}
		}
	}
	if respond != nil {
		return respond(req, n)
	}
	return runner.Completion{Status: runner.StatusOK, Content: okJSON("synthetic answer", false, "c001"), Usage: usage()}
}

func (b *fake) callCount() int { b.mu.Lock(); defer b.mu.Unlock(); return b.calls }
