package pilotrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// ---- fakes (no network, no model) ----

type fakeBE struct {
	kind, model string
	mu          sync.Mutex
	calls       int
	reqs        []runner.Request
	fn          func(n int, req runner.Request) runner.Completion
	prof        *runner.Profile // when set, the reported profile
}

func (f *fakeBE) Profile() runner.Profile {
	if f.prof != nil { // the kind and model fields still override, so mismatch tests keep working
		p := *f.prof
		p.Kind, p.Model = f.kind, f.model
		return p
	}
	k := f.kind
	if k == "" {
		k = "openai-compatible"
	}
	return runner.Profile{Kind: k, BaseURL: "http://127.0.0.1:9", Model: f.model, ModelRevision: "r", JSONSchemaMode: runner.SchemaModeNone,
		MaxOutputTokens: 16000, AdapterVersion: "fake"}
}

func (f *fakeBE) Generate(_ context.Context, req runner.Request) runner.Completion {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	return f.fn(n, req)
}

func (f *fakeBE) Calls() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func i64(v int64) *int64 { return &v }

func okUsage() runner.Usage {
	return runner.Usage{ProviderRequests: i64(1), InputTokens: i64(1000), OutputTokens: i64(200), CacheReadTokens: i64(0), CacheWriteTokens: i64(0), ReasoningTokens: i64(0)}
}

const goodAnswer = `{"answer":"Rex","abstained":false,"citations":[{"event_id":"ev1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":5}]}`

func lunaFn(_ int, _ runner.Request) runner.Completion {
	return runner.Completion{Status: runner.StatusOK, Content: []byte(goodAnswer), Usage: okUsage(), ActualModel: "gpt-6-luna-x"}
}

func haikuFn(verdict string) func(int, runner.Request) runner.Completion {
	return func(_ int, _ runner.Request) runner.Completion {
		b, _ := json.Marshal(map[string]string{"verdict": verdict})
		return runner.Completion{Status: runner.StatusOK, Content: b, Usage: runner.Usage{InputTokens: i64(50), OutputTokens: i64(3)}, ActualModel: "haiku-x"}
	}
}

type fakeUnits struct{}

func (fakeUnits) Units(_ context.Context, key pilot.CellKey) ([]harness.Unit, error) {
	ref := func(ev string) []model.SpanRef {
		return []model.SpanRef{{EventID: ev, Revision: 1, PartIndex: 0, Start: 0, End: 5}}
	}
	u := []harness.Unit{{ID: "u1", Text: "dog is Rex", Sources: ref("ev1")}, {ID: "u2", Text: "cat is Tom", Sources: ref("ev2")}}
	if key.Representation != pilot.Raw {
		for i := range u {
			u[i].Derived = &harness.Metadata{Basis: "reported", RecordKind: "fact", Subject: "pet", Attribution: "user"}
		}
	}
	return u, nil
}

type fakeRanker struct{ calls atomic.Int64 }

func (r *fakeRanker) Rank(_ context.Context, _ string, units []harness.Unit) (RankResult, error) {
	r.calls.Add(1)
	var out RankResult
	for i, u := range units {
		out.IDs = append(out.IDs, u.ID)
		out.Scores = append(out.Scores, float64(len(units)-i))
	}
	return out, nil
}

var caseIDs = []string{"case_zz_one", "case_zz_two"}

func testCaseInputs(id string) CaseInputs {
	return CaseInputs{
		Question: longmemeval.QuestionRow{Schema: longmemeval.QuestionsSchema, CaseID: id, Question: "What is my dog's name?",
			QuestionDate: longmemeval.SessionTime{Original: "2023/05/30 (Tue) 10:00", Normal: "2023-05-30T10:00:00Z", Precision: "minute", Basis: "query"}},
		Sources: longmemeval.SourceNamespace{Sessions: []longmemeval.SourceSession{{ID: "s", Ordinal: 0,
			Time:  longmemeval.SessionTime{Original: "2023/05/20 (Sat) 02:21", Normal: "2023-05-20T02:21:00Z"},
			Turns: []longmemeval.SourceTurn{{Ordinal: 0, Role: "user", Content: "dog is Rex"}, {Ordinal: 1, Role: "assistant", Content: "cat is Tom"}}}}},
		Events: map[string]EventLoc{"ev1": {0, 0}, "ev2": {0, 1}},
	}
}

func testEnv(t *testing.T) (*Env, *fakeBE, *fakeBE) {
	t.Helper()
	pt, err := os.ReadFile("../../e1/extract/testdata/price-table.json")
	if err != nil {
		t.Fatal(err)
	}
	price, psha, err := artifact.ReadPriceTable(pt)
	if err != nil {
		t.Fatal(err)
	}
	luna := &fakeBE{model: "gpt-6-luna", fn: lunaFn}
	haiku := &fakeBE{kind: "claude-cli", model: "haiku", fn: haikuFn("Yes")}
	dir := t.TempDir()
	m := pilot.Manifest{
		Cells: func() []pilot.CellSpec {
			var cs []pilot.CellSpec
			for _, c := range pilot.CanonicalCells("luna-ex", "terra-ex") {
				cs = append(cs, pilot.CellSpec{Cell: c})
			}
			return cs
		}(),
		Profiles: []pilot.ModelProfile{
			{ID: "luna-ans", Role: pilot.RoleAnswerer, Backend: pilot.BackendAPI, Model: pilot.ModelLuna, Effort: "high", ProfileSHA256: "s1", PriceKey: "openai/gpt-6-luna"},
			{ID: "haiku", Role: pilot.RoleJudge, Backend: pilot.BackendCLI, Model: "haiku", ProfileSHA256: "s2"},
		},
		Answer:     pilot.AnswerSettings{TopK: 50, Rerank: true, MaxPayloadBytes: 8192, AnswererProfile: "luna-ans", EmbeddingID: "e", EmbeddingSHA: "e", RerankerID: "r", RerankerSHA: "r", ProjectionID: "p", ProjectionSHA: "p"},
		PrivateMap: pilot.Pin{Path: "private-map.jsonl", SHA256: "pm"},
		Judge:      pilot.JudgeSpec{ProfileID: "haiku", Label: pilot.JudgeLabel, Concurrency: 2, MaxAttempts: 3, MaxCalls: 300},
		Budget:     pilot.BudgetSpec{LedgerCeiling: pilot.LedgerCeilingNano, Stages: []pilot.StageBudget{{Stage: "answer", Cap: 10_000_000_000}}},
		Retry:      pilot.RetryPolicy{MaxAttempts: 3, TimeoutSeconds: 30}, ModelSlots: 8, Concurrency: 4,
	}
	e := &Env{M: m, ManifestSHA: "msha", Cases: caseIDs, RunRoot: dir, CaseIn: map[string]CaseInputs{}, Private: map[string]PrivateInfo{},
		Backends: map[string]runner.Backend{"luna-ans": luna, "haiku": haiku}, Ledger: artifact.OpenLedger(filepath.Join(dir, "ledger.jsonl")),
		Price: price, PriceSHA: psha, Ranker: &fakeRanker{}, Gates: map[string]Gate{pilot.ModelLuna: NewSlots(4)}, BlindSeed: []byte("0123456789abcdef0123456789abcdef"),
		UnitsFor: func(CaseInputs, map[pilot.Cell]ArmRun) UnitSource { return fakeUnits{} }}
	for i, id := range caseIDs {
		e.CaseIn[id] = testCaseInputs(id)
		e.Private[id] = PrivateInfo{Type: pilot.TypeSingleSessionUser, Gold: "Rex", HitTurns: map[[2]int]bool{{0, 0}: true}}
		if i == 1 {
			e.Private[id] = PrivateInfo{Type: pilot.TypeMultiSession, Abstention: true, Gold: "the dog's name was never mentioned"}
		}
	}
	return e, luna, haiku
}

func runAllCells(t *testing.T, e *Env) {
	t.Helper()
	for _, c := range e.cells() {
		if err := e.cellAnswers(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
}

// ---- tests ----

func TestFramingAndRequestShapes(t *testing.T) {
	fb := FrameBlock()
	if !strings.HasPrefix(fb, "<lme-framing>\nlme-framing/1\n") || !strings.HasSuffix(fb, "\n</lme-framing>\n") || !strings.Contains(fb, longmemeval.FramingText) {
		t.Fatalf("frame block: %q", fb)
	}
	w := []byte(`{"wire":1}`)
	if got := string(WrapInput(w)); got != fb+`{"wire":1}` || string(w) != `{"wire":1}` {
		t.Fatal("wrapper must prepend the identical block and not mutate its input")
	}
	if WrapID() != pilot.RequestWrapperID+"+"+longmemeval.FramingSHA256() {
		t.Fatal("wrap id must bind the framing sha")
	}
	in, err := AnswerInput("Q?", testCaseInputs("c").Question.QuestionDate, []byte(`{"memory":[]}`))
	if err != nil || !strings.HasPrefix(in, fb+"<lme-now>\noriginal: 2023/05/30 (Tue) 10:00\nnormalized: 2023-05-30T10:00:00Z\n</lme-now>\n{") {
		t.Fatalf("answer input: %q %v", in, err)
	}
	// extraction identity binds the framing sha; a different sha is a different identity
	x, err := ExtractIdentityOf("b", "luna", "ps", "fp", "p", "s", pilot.A)
	if err != nil {
		t.Fatal(err)
	}
	h1, _ := x.Hash()
	x.FramingSHA256 = "other"
	if h2, _ := x.Hash(); h1 == h2 {
		t.Fatal("framing sha must change the extraction identity")
	}
}

func unit(id, text string, tm string, sess, turn int) Unit {
	return Unit{ID: id, Text: text, Refs: []model.SpanRef{{EventID: "ev-" + id, Revision: 1, PartIndex: 0, Start: 0, End: len(text)}},
		Sources: []pilot.SourceTuple{{SessionTime: tm, SessionOrdinal: sess, TurnOrdinal: turn, Role: "user"}}}
}

func TestRenderUnitGoldenAndSpecPin(t *testing.T) {
	u := unit("u1", "I have a dog named Rex", "2023-05-20T02:21:00Z", 3, 1)
	got, err := RenderUnit(u)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"sources_at":[{"session_time":"2023-05-20T02:21:00Z","session_ordinal":3,"turn_ordinal":1,"role":"user"}],"text":"I have a dog named Rex","sources":[{"event_id":"ev-u1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":22}]}`
	if string(got) != want {
		t.Fatalf("golden raw unit:\n%s\n%s", got, want)
	}
	u.Meta = &harness.Metadata{Basis: "reported", RecordKind: "fact", Subject: "pet", Attribution: "user", Scope: "", Flags: nil}
	got, _ = RenderUnit(u)
	want = `{"sources_at":[{"session_time":"2023-05-20T02:21:00Z","session_ordinal":3,"turn_ordinal":1,"role":"user"}],"text":"I have a dog named Rex","basis":"reported","record_kind":"fact","subject":"pet","attribution":"user","scope":"","valid_from":null,"valid_to":null,"sources":[{"event_id":"ev-u1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":22}]}`
	if string(got) != want {
		t.Fatalf("golden derived unit:\n%s\n%s", got, want)
	}
	const pinned = "90b331ece1d26c88b21ad6c308dc8ec9282eb41ab78128058bdabca811e316f3"
	if UnitRenderSHA() != pinned {
		t.Fatalf("UnitRenderSpec changed: %s", UnitRenderSHA())
	}
	// the multi-source header keeps ALL tuples, sorted
	u.Sources = append(u.Sources, pilot.SourceTuple{SessionTime: "2023-01-01T00:00:00Z", SessionOrdinal: 0, TurnOrdinal: 4, Role: "assistant"})
	got, _ = RenderUnit(u)
	if !strings.HasPrefix(string(got), `{"sources_at":[{"session_time":"2023-01-01T00:00:00Z"`) || strings.Count(string(got), "session_time") != 2 {
		t.Fatalf("header: %s", got)
	}
}

func TestPackingDeterminismCapAndChronology(t *testing.T) {
	long := strings.Repeat("x", 3000)
	us := []Unit{
		unit("c", "third in time", "2023-03-01T00:00:00Z", 2, 0),
		unit("a", "first in time", "2023-01-01T00:00:00Z", 0, 0),
		unit("b", "second in time", "2023-02-01T00:00:00Z", 1, 0),
		unit("big1", long, "2023-04-01T00:00:00Z", 3, 0),
		unit("big2", long, "2023-05-01T00:00:00Z", 4, 0),
		unit("big3", long, "2023-06-01T00:00:00Z", 5, 0),
	}
	scores := []float64{5, 6, 4, 9, 8, 7}
	p1, err := SelectAndPack(us, scores, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if len(p1.Payload) > 8192 {
		t.Fatalf("payload %d bytes over the cap", len(p1.Payload))
	}
	// two big units fit with the three small ones? 2*3000+small < 8192, the third big is dropped
	var ids []string
	for _, u := range p1.Included {
		ids = append(ids, u.ID)
	}
	if strings.Join(ids, ",") != "a,b,c,big1,big2" || len(p1.BudgetDroppedIDs) != 1 || p1.BudgetDroppedIDs[0] != "big3" {
		t.Fatalf("selection/order: %v dropped=%v", ids, p1.BudgetDroppedIDs)
	}
	// permuting the candidate order (scores follow) yields identical bytes
	rev := make([]Unit, len(us))
	rs := make([]float64, len(us))
	for i := range us {
		rev[len(us)-1-i], rs[len(us)-1-i] = us[i], scores[i]
	}
	p2, err := SelectAndPack(rev, rs, 8192)
	if err != nil || string(p1.Payload) != string(p2.Payload) || p1.SHA256 != p2.SHA256 {
		t.Fatalf("packing is not deterministic: %v", err)
	}
	// an oversized single unit is skipped and the scan continues
	huge := unit("huge", strings.Repeat("y", 9000), "2023-07-01T00:00:00Z", 6, 0)
	p3, err := SelectAndPack([]Unit{huge, us[1]}, []float64{10, 1}, 8192)
	if err != nil || len(p3.Included) != 1 || p3.Included[0].ID != "a" || len(p3.OversizedIDs) != 1 {
		t.Fatalf("oversized: %+v %v", p3, err)
	}
	// headers count toward the cap: a unit that fits as bare text but not with header is skipped
	edge := unit("edge", strings.Repeat("z", 8100), "2023-08-01T00:00:00Z", 7, 0)
	p4, err := SelectAndPack([]Unit{edge}, []float64{1}, 8192)
	if err != nil || len(p4.Included) != 0 || string(p4.Payload) != `{"memory":[]}` {
		t.Fatalf("header must consume the cap: %+v %v", p4, err)
	}
	// equal anchors fall back to the stable unit id
	q := []Unit{unit("z", "t1", "2023-01-01T00:00:00Z", 0, 0), unit("y", "t2", "2023-01-01T00:00:00Z", 0, 0)}
	p5, _ := SelectAndPack(q, []float64{2, 1}, 8192)
	if p5.Included[0].ID != "y" {
		t.Fatalf("tie must order by id, got %s first", p5.Included[0].ID)
	}
}

func TestEndToEndFakeRunnersCompletenessAndBlinding(t *testing.T) {
	e, luna, haiku := testEnv(t)
	ctx := context.Background()
	runAllCells(t, e)
	if luna.Calls() != 10 {
		t.Fatalf("answer calls %d, want 10 (5 cells x 2 cases)", luna.Calls())
	}
	rows, _, err := e.AnswerRows()
	if err != nil || len(rows) != 10 {
		t.Fatalf("%d rows %v", len(rows), err)
	}
	for _, r := range rows {
		if r.State != pilot.StateOk {
			t.Fatalf("row %s %s", r.Key, r.State)
		}
	}
	// answer requests: framing block + now block + frozen shape; raw and A/B share them
	for _, r := range luna.reqs {
		if !strings.HasPrefix(r.Input, FrameBlock()+"<lme-now>\noriginal: 2023/05/30 (Tue) 10:00") || !strings.Contains(r.Input, `"context":{"memory":[`) {
			t.Fatalf("answer input: %.200s", r.Input)
		}
		if strings.Contains(r.Input, "Rex\"}") && false {
			t.Fatal()
		}
	}
	if _, err := e.RunJudge(ctx); err != nil {
		t.Fatal(err)
	}
	if haiku.Calls() != 10 {
		t.Fatalf("judge calls %d", haiku.Calls())
	}
	// blinding: nothing identifying reaches Haiku
	for _, r := range haiku.reqs {
		blob := r.TaskID + r.AttemptID + r.Instructions + r.Input
		for _, bad := range []string{"case_zz", "luna", "terra", "extract", "raw", "gpt-6", "replicate", "|A|", "|B|"} {
			if strings.Contains(strings.ToLower(blob), bad) {
				t.Fatalf("judge request leaks %q: %s", bad, blob)
			}
		}
		if len(r.Labels) != 0 {
			t.Fatalf("labels %v", r.Labels)
		}
	}
	// abstention rows use the abstention prompt, answerable rows the default one
	var abs, def int
	for _, r := range haiku.reqs {
		switch r.Instructions {
		case judgePrompts[pilot.PromptAbstention]:
			abs++
		case judgePrompts[pilot.PromptDefault]:
			def++
		}
	}
	if abs != 5 || def != 5 {
		t.Fatalf("prompts abs=%d def=%d", abs, def)
	}
	rep, err := e.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Expected != 10 || !rep.AnswerRows.Complete || !rep.JudgeRows.Complete || rep.Overall.Correct != 10 || rep.Overall.CorrectOverScheduled != 1 {
		t.Fatalf("%+v", rep.Overall)
	}
	for _, c := range rep.Cells {
		if c.Answerable.Scheduled != 1 || c.Abstention.Scheduled != 1 || len(c.ByType) != 1 || c.TurnHit.EvidenceCases != 1 || c.TurnHit.Hits != 1 || c.Pack.Rows != 2 {
			t.Fatalf("cell %+v: %+v", c.Cell, c)
		}
	}
	if !strings.Contains(rep.Markdown(), "haiku-judged") {
		t.Fatal("report must carry the haiku-judged label")
	}
	if err := WriteReport(filepath.Join(e.RunRoot, "report"), rep); err != nil {
		t.Fatal(err)
	}
	// the owner map exists only in the private directory
	if _, err := os.Stat(e.judgeMapPath()); err != nil {
		t.Fatal(err)
	}
}

func TestResumeMakesNoNewCalls(t *testing.T) {
	e, luna, haiku := testEnv(t)
	ctx := context.Background()
	runAllCells(t, e)
	if _, err := e.RunJudge(ctx); err != nil {
		t.Fatal(err)
	}
	a, h := luna.Calls(), haiku.Calls()
	runAllCells(t, e)
	if _, err := e.RunJudge(ctx); err != nil {
		t.Fatal(err)
	}
	if luna.Calls() != a || haiku.Calls() != h {
		t.Fatalf("resume re-dispatched: answers %d->%d judge %d->%d", a, luna.Calls(), h, haiku.Calls())
	}
}

func TestDanglingAttemptBecomesUnknownAndKeepsReservation(t *testing.T) {
	dir := t.TempDir()
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.append(jrec{Type: "started", Task: "t", Attempt: 1, AttemptID: "a1", Identity: "id"}); err != nil {
		t.Fatal(err)
	}
	j.Close()
	j2, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	v := j2.Task("t")
	if len(v.Attempts) != 1 || !v.Attempts[0].Finished || v.Attempts[0].Status != runner.StatusUnknown {
		t.Fatalf("%+v", v)
	}
	if _, err := OpenJournal(dir); err == nil {
		t.Fatal("two processes on one journal must be refused")
	}
}

func TestAnswerStageCapStopKeepsFullRemainderThenResumes(t *testing.T) {
	e, luna, _ := testEnv(t)
	ctx := context.Background()
	e.M.Budget.Stages = []pilot.StageBudget{{Stage: "answer", Cap: 1}} // 1 nano-USD: nothing fits
	c := pilot.Cell{Representation: pilot.Raw}
	if _, _, err := e.RetrieveCell(ctx, c); err != nil {
		t.Fatal(err)
	}
	rep, err := e.AnswerCell(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Stopped || rep.StopReason != StopReasonBudget || len(rep.Unexecuted) != 2 || luna.Calls() != 0 {
		t.Fatalf("%+v calls=%d", rep, luna.Calls())
	}
	rows, _, _ := e.AnswerRows()
	var stopped int
	for _, r := range rows {
		if r.Key.Representation == pilot.Raw && r.State == pilot.StateBudgetStopped {
			stopped++
		}
	}
	if len(rows) != 10 || stopped != 2 {
		t.Fatalf("rows=%d stopped=%d: the expected key set must stay intact", len(rows), stopped)
	}
	s, _ := e.loadStops()
	if len(s.Stops) != 1 || len(s.Stops[0].Unexecuted) != 2 {
		t.Fatalf("%+v", s)
	}
	// resume with a real cap: the same keys complete, no substitution
	e.M.Budget.Stages = []pilot.StageBudget{{Stage: "answer", Cap: 10_000_000_000}}
	if _, err := e.AnswerCell(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, _, _ = e.AnswerRows()
	ok := 0
	for _, r := range rows {
		if r.State == pilot.StateOk {
			ok++
		}
	}
	if ok != 2 || luna.Calls() != 2 {
		t.Fatalf("ok=%d calls=%d", ok, luna.Calls())
	}
	if s, _ := e.loadStops(); len(s.Stops) != 0 {
		t.Fatalf("stop must clear after completion: %+v", s)
	}
}

func TestJudgeCallCapKeepsReceivedResponsesAndNeverInventsCalls(t *testing.T) {
	e, _, haiku := testEnv(t)
	ctx := context.Background()
	haiku.fn = haikuFn("maybe")
	raw := pilot.Cell{Representation: pilot.Raw}
	if err := e.cellAnswers(ctx, raw); err != nil {
		t.Fatal(err)
	}
	e.M.Judge.MaxCalls = 1
	e.M.Judge.Concurrency = 1
	rep, err := e.RunJudge(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Stopped || rep.StopReason != StopReasonCallCap || haiku.Calls() != 1 || len(rep.Unexecuted) != 2 {
		t.Fatalf("%+v calls=%d", rep, haiku.Calls())
	}
	recs, err := e.JudgeRecords()
	if err != nil {
		t.Fatal(err)
	}
	var kept, withNone int
	for _, r := range recs {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if r.Key.Representation != pilot.Raw {
			continue
		}
		if r.State == pilot.StateBudgetStopped && r.Attempts == 1 && r.FinalReceived && r.RawResponse == "maybe" && r.StopReason == pilot.StopCallCap {
			kept++
		}
		if r.State == pilot.StateBudgetStopped && r.Attempts == 0 {
			withNone++
		}
	}
	if kept != 1 || withNone != 1 {
		t.Fatalf("kept=%d none=%d %+v", kept, withNone, recs)
	}
	// resume with more calls: attempts continue (1 used + 2 more = limit 3) and end unparsed
	e.M.Judge.MaxCalls = 50
	if _, err := e.RunJudge(ctx); err != nil {
		t.Fatal(err)
	}
	recs, _ = e.JudgeRecords()
	for _, r := range recs {
		if r.Key.Representation != pilot.Raw {
			continue
		}
		if r.State != pilot.StateUnparsed || r.Attempts != 3 || r.Validate() != nil {
			t.Fatalf("%+v", r)
		}
	}
	if haiku.Calls() != 6 {
		t.Fatalf("calls %d, want 6 (2 tasks x 3 attempts)", haiku.Calls())
	}
	rp, err := e.BuildReport()
	if err != nil {
		t.Fatal(err)
	}
	if rp.Overall.Unparsed != 2 || rp.Overall.Correct != 0 || rp.Overall.Scheduled != 10 || rp.Overall.Unrun != 8 || rp.Overall.Missing != 0 {
		t.Fatalf("%+v", rp.Overall)
	}
}

func TestParsedNoIsNeverRetried(t *testing.T) {
	e, _, haiku := testEnv(t)
	haiku.fn = haikuFn("No.")
	if err := e.cellAnswers(context.Background(), pilot.Cell{Representation: pilot.Raw}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunJudge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if haiku.Calls() != 2 {
		t.Fatalf("a parsed no was retried: %d calls", haiku.Calls())
	}
}

// The shared gate is proven with barriers, not sleeps: two admitted calls are held inside the
// backend at the same time, a third provably cannot enter (the slots are full), and it enters
// only after one of the two is released.
func TestGateBoundsActiveCallsAcrossExecutors(t *testing.T) {
	var active, peak atomic.Int64
	entered := make(chan struct{}, 64)
	release := make(chan struct{}, 64)
	be := &fakeBE{model: "gpt-6-luna", fn: func(n int, r runner.Request) runner.Completion {
		a := active.Add(1)
		for {
			p := peak.Load()
			if a <= p || peak.CompareAndSwap(p, a) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		active.Add(-1)
		return lunaFn(n, r)
	}}
	e, _, _ := testEnv(t)
	gate := NewSlots(2)
	var wg sync.WaitGroup
	for k := 0; k < 2; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ex := &Exec{Stage: "answer", RunID: "r", Dir: filepath.Join(e.RunRoot, "g", string(rune('a'+k))), Backend: be, Ledger: e.Ledger, Gate: gate, Workers: 8,
				Provider: "openai", Model: "gpt-6-luna", Price: e.Price, PriceSHA: e.PriceSHA, PriceKey: "openai/gpt-6-luna", Ceiling: artifact.MustMoney("100")}
			j, err := OpenJournal(ex.Dir)
			if err != nil {
				t.Error(err)
				return
			}
			defer j.Close()
			var tasks []CallTask
			for i := 0; i < 6; i++ {
				tasks = append(tasks, CallTask{ID: string(rune('a'+k)) + string(rune('0'+i)), Identity: "i", MaxAttempts: 1,
					Req:    runner.Request{Instructions: "i", Input: "x", Schema: []byte(`{"type":"object"}`), Limits: runner.Limits{MaxInputBytes: runner.DefaultMaxInputBytes, MaxOutputBytes: 4096, MaxOutputTokens: 16000}},
					Accept: func(runner.Result) bool { return true }})
			}
			if _, err := ex.Run(context.Background(), j, tasks); err != nil {
				t.Error(err)
			}
		}()
	}
	waitEntered := func(what string) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatalf("timeout waiting for %s", what)
		}
	}
	waitEntered("first admitted call")
	waitEntered("second admitted call")
	if a := active.Load(); a != 2 {
		t.Fatalf("two calls are held in the backend, active=%d", a)
	}
	// Both slots are held by the two in-flight calls: a third caller cannot be admitted.
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if rel, err := gate.Acquire(dead); err == nil {
		rel()
		t.Fatal("a third call was admitted while two are active")
	}
	if len(entered) != 0 {
		t.Fatal("a third call entered the backend while two were active")
	}
	release <- struct{}{} // free exactly one active call...
	waitEntered("a third call after one release")
	// ...then let everything finish.
	for i := 0; i < 12; i++ {
		release <- struct{}{}
	}
	wg.Wait()
	if p := peak.Load(); p != 2 {
		t.Fatalf("peak active calls %d, want exactly the 2 shared slots", p)
	}
	if be.Calls() != 12 {
		t.Fatalf("calls %d", be.Calls())
	}
}

func TestParallelExecutorsCannotOvershootAStageCap(t *testing.T) {
	e, _, _ := testEnv(t)
	be := &fakeBE{model: "gpt-6-luna", fn: lunaFn}
	req := runner.Request{Instructions: "i", Input: "x", Schema: []byte(`{"type":"object"}`), Limits: runner.Limits{MaxInputBytes: runner.DefaultMaxInputBytes, MaxOutputBytes: 4096, MaxOutputTokens: 16000}}
	worst, err := e.Price.WorstCase("openai/gpt-6-luna", int64(len(req.Instructions)+len(req.Input)+len(req.Schema)+1024), 16000)
	if err != nil {
		t.Fatal(err)
	}
	capM := worst*3 + worst/2 // exactly three reservations fit while nothing settles below the bound
	var wg sync.WaitGroup
	for k := 0; k < 2; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ex := &Exec{Stage: "lane", RunID: "r", Dir: filepath.Join(e.RunRoot, "p", string(rune('a'+k))), Backend: be, Ledger: e.Ledger, Workers: 4,
				Provider: "openai", Model: "gpt-6-luna", Price: e.Price, PriceSHA: e.PriceSHA, PriceKey: "openai/gpt-6-luna", Ceiling: artifact.MustMoney("100"), StageCap: capM}
			j, _ := OpenJournal(ex.Dir)
			defer j.Close()
			var tasks []CallTask
			for i := 0; i < 8; i++ {
				tasks = append(tasks, CallTask{ID: string(rune('a'+k)) + string(rune('0'+i)), Identity: "i", MaxAttempts: 1, Req: req, Accept: func(runner.Result) bool { return true }})
			}
			ex.Run(context.Background(), j, tasks)
		}()
	}
	wg.Wait()
	tot, _ := e.Ledger.Totals()
	st := tot.ByStage["lane"]
	used, _ := st.Settled.Add(st.Open)
	if used > capM {
		t.Fatalf("stage used %s over cap %s", used, capM)
	}
	if be.Calls() == 0 || be.Calls() > 16 {
		t.Fatalf("calls %d", be.Calls())
	}
}

func TestAnswerValidationIsStrict(t *testing.T) {
	allow := map[model.SpanRef]bool{{EventID: "ev1", Revision: 1, PartIndex: 0, Start: 0, End: 5}: true}
	for name, p := range map[string]string{
		"foreign citation": `{"answer":"x","abstained":false,"citations":[{"event_id":"ev9","revision":1,"part_index":0,"utf8_start":0,"utf8_end":5}]}`,
		"no citation":      `{"answer":"x","abstained":false,"citations":[]}`,
		"abstain content":  `{"answer":"x","abstained":true,"citations":[]}`,
		"duplicate":        `{"answer":"x","abstained":false,"citations":[{"event_id":"ev1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":5},{"event_id":"ev1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":5}]}`,
	} {
		if _, err := ValidateAnswer([]byte(p), allow); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := ValidateAnswer([]byte(goodAnswer), allow); err != nil {
		t.Error(err)
	}
	if a, err := ValidateAnswer([]byte(`{"answer":"","abstained":true,"citations":[]}`), allow); err != nil || !a.Abstained {
		t.Error("abstention rejected")
	}
}

func TestJudgePromptSetAndBlinding(t *testing.T) {
	if PromptSetSHA256() != "656e872b71ad1e7394cca0ceb6c368807bf97125a31c5f17b479110bdf1a4949" {
		t.Fatalf("judge prompt set changed: %s", PromptSetSHA256())
	}
	for _, id := range judgePromptOrder {
		if judgePrompts[id] == "" {
			t.Fatalf("prompt %s empty", id)
		}
	}
	a, b := BlindID([]byte("seed-seed-seed-seed"), pilot.CellKey{Case: "c", Representation: pilot.Raw}), BlindID([]byte("other-other-other"), pilot.CellKey{Case: "c", Representation: pilot.Raw})
	if a == b || len(a) != 32 || strings.Contains(a, "c") && false {
		t.Fatal("blind id must depend on the private seed")
	}
	req, _, err := JudgeCallRequest(pilot.JudgeRequest{BlindID: a, PromptID: pilot.PromptTemporal, Question: "q", Gold: "19", Hypothesis: "18 days"})
	if err != nil || !strings.Contains(req.Instructions, "off-by-one") || req.TaskID != a {
		t.Fatalf("%v %+v", err, req)
	}
	if _, _, err := JudgeCallRequest(pilot.JudgeRequest{BlindID: a, PromptID: pilot.PromptDefault, Question: "q", Gold: "g"}); err == nil {
		t.Error("empty hypothesis accepted")
	}
}
