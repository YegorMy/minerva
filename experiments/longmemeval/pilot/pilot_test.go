package pilot

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func synthManifest() Manifest {
	cases := make([]string, PilotCases)
	for i := range cases {
		cases[i] = fmt.Sprintf("case_%02d", i)
	}
	pin := func(n string) Pin { return Pin{Path: n, SHA256: "sha-" + n} }
	cells := CanonicalCells("luna", "terra")
	specs := make([]CellSpec, len(cells))
	for i, c := range cells {
		specs[i] = CellSpec{Cell: c}
		if c.Representation != Raw {
			f := pin("freeze-" + c.ExtractorProfile + string(c.Representation))
			specs[i].Freeze = &f
		}
	}
	return Manifest{
		Schema: ManifestSchema, BenchmarkManifest: pin("manifest.json"), SamplePlan: pin("sample-plan.json"), PrivateMap: pin("private-map.jsonl"),
		PilotSHA256: "pilot-sha", PilotCases: cases, Replicates: MainReplicas,
		WrapperID: RequestWrapperID, FramingID: "lme-framing/1", FramingSHA256: "framing-sha",
		Cells: specs,
		Profiles: []ModelProfile{
			{ID: "luna", Role: RoleExtractor, Backend: "openai", Model: "gpt-6-luna", Effort: "high", ProfileSHA256: "p1", PriceKey: "luna"},
			{ID: "terra", Role: RoleExtractor, Backend: "openai", Model: "gpt-6.1-terra", Effort: "high", ProfileSHA256: "p2", PriceKey: "terra"},
			{ID: "answerer", Role: RoleAnswerer, Backend: "openai", Model: "gpt-6-luna", Effort: "high", ProfileSHA256: "p3", PriceKey: "luna"},
			{ID: "haiku", Role: RoleJudge, Backend: "claude-cli", Model: "haiku", ProfileSHA256: "p4"},
		},
		ExtractPrompts: pin("prompts"),
		Answer: AnswerSettings{TopK: PinnedTopK, Rerank: true, MaxPayloadBytes: PinnedMaxPayloadBytes,
			SelectionRule: SelectionRuleScorePack, OrderingRule: OrderingChronological, UnitRenderSHA: "ur",
			EmbeddingID: "bge", EmbeddingSHA: "bge-sha", RerankerID: "rr", RerankerSHA: "rr-sha",
			ProjectionID: "canonical-v2", ProjectionSHA: "proj-sha",
			AnswerPromptSHA: "ap", AnswerSchemaSHA: "as", AnswererProfile: "answerer"},
		Judge: JudgeSpec{ProfileID: "haiku", Label: JudgeLabel, PromptSetSHA256: "jp", ParserID: JudgeParserID,
			GoldFormatID: GoldFormatID, Concurrency: 2, MaxAttempts: JudgeMaxAttempts, MaxTasks: 250, MaxCalls: JudgeMaxCallsPilot},
		Budget: BudgetSpec{LedgerPath: LedgerPath, LedgerSHA256: "ledger", PriceTable: pin("price"), LedgerCeiling: LedgerCeilingNano,
			SpentBefore: 3_343_056_125 + 1_100_000_000, StopOnExceeded: true,
			Stages: []StageBudget{{"extract:terra", ExtractCapTerra}, {"extract:luna", ExtractCapLuna}, {"answer", AnswerCapNano}}},
		Concurrency: 4, ModelSlots: 8, Retry: RetryPolicy{MaxAttempts: 3, TimeoutSeconds: 300, BackoffMillis: 1000},
		Order: RunOrder{RawFirst: true, Lanes: []Lane{{"luna", []Representation{A, B}}, {"terra", []Representation{A, B}}}},
		Build: BuildPin{BinarySHA256: "bin", SourceRev: "rev"},
	}
}

func TestManifestRoundTrip(t *testing.T) {
	m := synthManifest()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var got Manifest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m, got) {
		t.Fatal("round trip changed the manifest")
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestManifestRejects(t *testing.T) {
	for name, mut := range map[string]func(*Manifest){
		"duplicate cell":   func(m *Manifest) { m.Cells[2] = m.Cells[1] },
		"missing cell":     func(m *Manifest) { m.Cells = m.Cells[:4] },
		"duplicate case":   func(m *Manifest) { m.PilotCases[1] = m.PilotCases[0] },
		"raw with freeze":  func(m *Manifest) { f := Pin{"f", "s"}; m.Cells[0].Freeze = &f },
		"raw with model":   func(m *Manifest) { m.Cells[0].ExtractorProfile = "luna" },
		"official judge":   func(m *Manifest) { m.Judge.OfficialScore = true },
		"ceiling":          func(m *Manifest) { m.Budget.LedgerCeiling = 200_000_000_000 },
		"missing stage":    func(m *Manifest) { m.Budget.Stages = m.Budget.Stages[:2] },
		"duplicate stage":  func(m *Manifest) { m.Budget.Stages[1] = m.Budget.Stages[0] },
		"unknown stage":    func(m *Manifest) { m.Budget.Stages[2].Stage = "judge" },
		"call cap":         func(m *Manifest) { m.Judge.MaxCalls = 301 },
		"attempts":         func(m *Manifest) { m.Judge.MaxAttempts = 4 },
		"answerer terra":   func(m *Manifest) { m.Profiles[2].Model = ModelTerra },
		"extractor effort": func(m *Manifest) { m.Profiles[1].Effort = "low" },
		"two luna":         func(m *Manifest) { m.Profiles[1].Model = ModelLuna },
		"missing proj pin": func(m *Manifest) { m.Answer.ProjectionSHA = "" },
		"caps over budget": func(m *Manifest) { m.Budget.Stages[0].Cap = 99_000_000_000 },
		"dirty build":      func(m *Manifest) { m.Build.Dirty = true },
		"slots over 8":     func(m *Manifest) { m.ModelSlots = 9 },
		"slots below conc": func(m *Manifest) { m.ModelSlots = 2 },
		"top-k changed":    func(m *Manifest) { m.Answer.TopK = 20 },
		"lane order":       func(m *Manifest) { m.Order.Lanes[0].Order = []Representation{B, A} },
	} {
		m := synthManifest()
		mut(&m)
		if m.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCompleteness(t *testing.T) {
	m := synthManifest()
	exp, err := ExpectedKeys(m.PilotCases, specCells(m.Cells), 1)
	if err != nil || len(exp) != 250 {
		t.Fatalf("expected 250 keys, got %d err %v", len(exp), err)
	}
	rows := make([]Row, len(exp))
	for i, k := range exp {
		rows[i] = Row{k, StateOk}
	}
	c, err := CheckCompleteness(exp, rows)
	if err != nil || !c.Complete {
		t.Fatalf("complete set rejected: %+v %v", c, err)
	}
	// failed and unknown stay explicit, missing is reported, nothing is dropped.
	rows[0].State, rows[1].State = StateFailed, StateUnknown
	c, err = CheckCompleteness(exp, rows[:249])
	if err != nil || c.Complete || c.ByState[StateMissing] != 1 || c.ByState[StateFailed] != 1 ||
		c.ByState[StateUnknown] != 1 || len(c.Missing) != 1 {
		t.Fatalf("bad accounting: %+v %v", c, err)
	}
	foreign := append(append([]Row{}, rows...), Row{CellKey{Case: "other", Representation: Raw}, StateOk})
	if _, err = CheckCompleteness(exp, foreign); err == nil {
		t.Error("foreign case accepted")
	}
	dup := append(append([]Row{}, rows...), rows[5])
	if _, err = CheckCompleteness(exp, dup); err == nil {
		t.Error("duplicate row accepted")
	}
	extra := append(append([]Row{}, rows...), Row{exp[0], StateOk})
	extra[len(extra)-1].Key.Replicate = 1
	if _, err = CheckCompleteness(exp, extra); err == nil {
		t.Error("extra replicate accepted")
	}
	rows[2].State = StateMissing
	if _, err = CheckCompleteness(exp, rows); err == nil {
		t.Error("recorded missing state accepted")
	}
}

func TestCellKeyRules(t *testing.T) {
	if (CellKey{Case: "c", Representation: Raw, ExtractorProfile: "luna"}).Validate() == nil {
		t.Error("raw with extractor accepted")
	}
	if (CellKey{Case: "c", Representation: A}).Validate() == nil {
		t.Error("A without extractor accepted")
	}
	if _, err := ExpectedKeys([]string{"c"}, []Cell{{Raw, ""}, {Raw, ""}}, 1); err == nil {
		t.Error("duplicate cell accepted")
	}
}

func TestIdentityAndJudge(t *testing.T) {
	if _, ok := reflect.TypeOf(ExtractIdentity{}).FieldByName("QuestionDate"); ok {
		t.Fatal("extraction identity must not carry question_date")
	}
	e := ExtractIdentity{Stage: StageExtract, WrapperID: RequestWrapperID, FramingID: "f", FramingSHA256: "s", BaseRequestSHA256: "b",
		ProfileID: "luna", ProfileSHA256: "ps", FinalRequestSHA: "fr", PromptSHA256: "p", SchemaSHA256: "x", Representation: "A"}
	h1, err := e.Hash()
	if err != nil {
		t.Fatal(err)
	}
	e.FramingSHA256 = "other"
	if h2, _ := e.Hash(); h1 == h2 {
		t.Error("framing hash is not part of identity")
	}
	a := AnswerIdentity{Stage: StageAnswer, WrapperID: RequestWrapperID, FramingID: "f", FramingSHA256: "s", BaseRequestSHA256: "b",
		ProfileID: "answerer", ProfileSHA256: "ps", FinalRequestSHA: "fr", PromptSHA256: "p", SchemaSHA256: "x", PayloadSHA256: "pl",
		Cell: Cell{Raw, ""}}
	if _, err := a.Hash(); err == nil {
		t.Error("answer identity without question_date accepted")
	}
	a.QuestionDate = "2023/05/20 (Sat) 02:21"
	if _, err := a.Hash(); err != nil {
		t.Error(err)
	}
	a.Cell = Cell{A, ""}
	if _, err := a.Hash(); err == nil {
		t.Error("answer identity with an invalid cell accepted")
	}
	typ := reflect.TypeOf(JudgeRequest{})
	for _, f := range []string{"case", "cell", "representation", "extractor", "replicate", "model"} {
		for i := 0; i < typ.NumField(); i++ {
			if strings.Contains(strings.ToLower(typ.Field(i).Name), f) {
				t.Errorf("judge request exposes %s", f)
			}
		}
	}
	for raw, want := range map[string]string{`"Paris"`: "Paris", `3`: "3", `2.50`: "2.50"} {
		if got, err := FormatGold(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("FormatGold(%s)=%q %v", raw, got, err)
		}
	}
	for _, raw := range []string{`null`, `true`, `[1]`, `""`, `1 2`, `3]`, `"x"}`} {
		if _, err := FormatGold(json.RawMessage(raw)); err == nil {
			t.Errorf("FormatGold(%s) accepted", raw)
		}
	}
	if p, _ := JudgePromptID(TypeTemporalReasoning, true); p != PromptAbstention {
		t.Error("abstention must win")
	}
	if ParseVerdict("Yes.") != VerdictYes || ParseVerdict("No") != VerdictNo || ParseVerdict("maybe") != VerdictUnparsed {
		t.Error("verdict parser")
	}
}

func TestJudgeRecordsAndTally(t *testing.T) {
	k := func(c string) CellKey { return CellKey{Case: c, Representation: Raw} }
	rec := func(c string, st RowState, att int, earlier []string, raw string, v Verdict) JudgeRecord {
		refs := make([]string, att)
		for i := range refs {
			refs[i] = fmt.Sprintf("j/%s/%d", c, i+1)
		}
		return JudgeRecord{Key: k(c), State: st, BlindID: "b" + c, PromptID: PromptDefault, AttemptLimit: 3, Attempts: att, AttemptRefs: refs,
			EarlierResponses: earlier, FinalReceived: raw != "", RawResponse: raw, Verdict: v}
	}
	bad := map[string]JudgeRecord{
		"arbitrary verdict":  rec("a", StateOk, 1, nil, "Yes", Verdict("banana")),
		"contradiction":      rec("a", StateOk, 1, nil, "No", VerdictYes),
		"ok without raw":     rec("a", StateOk, 1, nil, "", VerdictYes),
		"retried parsed":     rec("a", StateOk, 2, []string{"No"}, "Yes", VerdictYes),
		"early unparsed":     rec("a", StateUnparsed, 2, []string{"?"}, "?", VerdictUnparsed),
		"verdict on failure": rec("a", StateFailed, 1, nil, "", VerdictYes),
		"no ids":             {Key: k("a"), State: StateOk, AttemptLimit: 3, Attempts: 1, AttemptRefs: []string{"r"}, FinalReceived: true, RawResponse: "Yes", Verdict: VerdictYes},
	}
	for n, r := range bad {
		if r.Validate() == nil {
			t.Errorf("%s accepted", n)
		}
	}
	exp := []CellKey{k("a"), k("b"), k("c"), k("d"), k("e")}
	recs := []JudgeRecord{
		rec("a", StateOk, 1, nil, "Yes", VerdictYes),
		rec("b", StateOk, 2, []string{"hmm"}, "No.", VerdictNo),
		rec("c", StateUnparsed, 3, []string{"?", "??"}, "???", VerdictUnparsed),
		rec("d", StateFailed, 1, nil, "", ""),
	}
	for _, r := range recs {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	tl, err := Tally(exp, recs)
	if err != nil || tl.Scheduled != 5 || tl.Correct != 1 || tl.Parsed != 2 || tl.Unparsed != 1 || tl.Failed != 1 || tl.Missing != 1 {
		t.Fatalf("%+v %v", tl, err)
	}
	if tl.CorrectOverScheduled() != 0.2 {
		t.Error("correct/all-scheduled must count unparsed and missing as 0")
	}
	if v, ok := tl.CorrectOverParsed(); !ok || v != 0.5 {
		t.Error("correct/parsed")
	}
	if _, err := Tally(exp, append(recs, recs[0])); err == nil {
		t.Error("duplicate judgment accepted")
	}
}

func TestDevPlanAndMeasurement(t *testing.T) {
	p := NewDevCheckPlan("f", "luna", "terra")
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.ExtractionTasks != 232 || p.AnswerTasks != 5 || p.JudgeTasks != 5 || p.JudgeMaxCalls != 15 {
		t.Fatalf("%+v", p)
	}
	for n, mut := range map[string]func(*DevCheckPlan){
		"other case":  func(p *DevCheckPlan) { p.DevCases = []string{"c"} },
		"three cases": func(p *DevCheckPlan) { p.DevCases = []string{DevCaseID, DevCaseID, DevCaseID} },
		"same lane":   func(p *DevCheckPlan) { p.Extractors = []string{"luna", "luna"} },
		"quality":     func(p *DevCheckPlan) { p.ReportQuality = true },
		"old records": func(p *DevCheckPlan) { p.ReusesOldRecord = true },
		"cap":         func(p *DevCheckPlan) { p.CeilingNano = 5_000_000_000 },
		"judge calls": func(p *DevCheckPlan) { p.JudgeMaxCalls = 16 },
	} {
		q := NewDevCheckPlan("f", "luna", "terra")
		mut(&q)
		if q.Validate() == nil {
			t.Errorf("%s accepted", n)
		}
	}
	m1 := DevCheckMeasurement{Key: CellKey{Case: DevCaseID, Representation: A, ExtractorProfile: "luna"}, Stage: StageExtract, Segment: "s1", Attempt: 1, RequestSHA256: "r"}
	m2 := m1
	m2.Attempt = 2
	if m1.Validate() != nil || m1.ID() == m2.ID() {
		t.Error("attempts must be distinct")
	}
	m1.Segment = ""
	if m1.Validate() == nil {
		t.Error("extraction measurement without segment accepted")
	}
}

func TestOrderAnchor(t *testing.T) {
	multi := []SourceTuple{{"2023-05-20T10:00:00Z", 3, 4, "user"}, {"2023-05-19T09:00:00Z", 7, 2, "assistant"}}
	a, err := OrderAnchor(multi)
	if err != nil || a.SessionOrdinal != 7 {
		t.Fatalf("anchor %+v %v", a, err)
	}
	if got := SortSources(multi); got[0].SessionOrdinal != 7 || len(got) != 2 || multi[0].SessionOrdinal != 3 {
		t.Error("sort must keep all sources and not mutate the input")
	}
	one := []SourceTuple{{"2023-05-19T09:00:00Z", 7, 2, "assistant"}}
	if l, _ := UnitLess(multi, "u2", one, "u1"); l {
		t.Error("equal anchors must tie-break by unit id")
	}
	if l, _ := UnitLess(one, "u1", multi, "u2"); !l {
		t.Error("unit id tie-break")
	}
	if _, err := OrderAnchor(nil); err == nil {
		t.Error("unit without sources accepted")
	}
}
