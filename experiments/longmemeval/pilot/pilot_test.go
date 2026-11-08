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
		Schema: ManifestSchema, BenchmarkManifest: pin("manifest.json"), SamplePlan: pin("sample-plan.json"),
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
			SelectionRule: SelectionRuleE1Pack, OrderingRule: OrderingChronological, EmbeddingID: "bge", RerankerID: "rr",
			AnswerPromptSHA: "ap", AnswerSchemaSHA: "as", AnswererProfile: "answerer"},
		Judge: JudgeSpec{ProfileID: "haiku", Label: JudgeLabel, PromptSetSHA256: "jp", ParserID: JudgeParserID,
			GoldFormatID: GoldFormatID, Concurrency: 2, MaxAttempts: 2},
		Budget: BudgetSpec{LedgerPath: LedgerPath, LedgerSHA256: "ledger", PriceTable: pin("price"), Ceiling: CeilingNano,
			SpentBefore: 3_343_056_125, StopOnExceeded: true,
			Stages: []StageBudget{{"extract:terra", 40_000_000_000}, {"extract:luna", 10_000_000_000}, {"answer", 20_000_000_000}}},
		Concurrency: 4, Retry: RetryPolicy{MaxAttempts: 3, TimeoutSeconds: 300, BackoffMillis: 1000},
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
		"ceiling":          func(m *Manifest) { m.Budget.Ceiling = 200_000_000_000 },
		"caps over budget": func(m *Manifest) { m.Budget.Stages[0].Cap = 99_000_000_000 },
		"dirty build":      func(m *Manifest) { m.Build.Dirty = true },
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
		ProfileID: "luna", PromptSHA256: "p", SchemaSHA256: "x", Representation: "A"}
	h1, err := e.Hash()
	if err != nil {
		t.Fatal(err)
	}
	e.FramingSHA256 = "other"
	if h2, _ := e.Hash(); h1 == h2 {
		t.Error("framing hash is not part of identity")
	}
	a := AnswerIdentity{Stage: StageAnswer, WrapperID: RequestWrapperID, FramingID: "f", FramingSHA256: "s", BaseRequestSHA256: "b",
		ProfileID: "answerer", PromptSHA256: "p", SchemaSHA256: "x", PayloadSHA256: "pl"}
	if _, err := a.Hash(); err == nil {
		t.Error("answer identity without question_date accepted")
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
	for _, raw := range []string{`null`, `true`, `[1]`, `""`, `1 2`} {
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
	if (JudgeRecord{Key: CellKey{Case: "c", Representation: Raw}, State: StateOk}).Validate() == nil {
		t.Error("ok judgment without raw response accepted")
	}
	if (DevCheckPlan{DevCases: []string{"a", "b", "c"}, Extractors: []string{"l", "t"}, FramingSHA256: "f", CeilingNano: 1, ReportQuality: true}).Validate() == nil {
		t.Error("dev check with quality accepted")
	}
}
