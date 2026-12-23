package devrun

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	embedfake "github.com/YegorMy/minerva/embed/fake"

	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	lme "github.com/YegorMy/minerva/experiments/longmemeval"
	"github.com/YegorMy/minerva/experiments/longmemeval/judgespec"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
	rerankfake "github.com/YegorMy/minerva/rerank/fake"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

func writeTest(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*Plan, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "benchmark")
	var items []lme.RawItem
	for i := 0; i < 3; i++ {
		items = append(items, lme.RawItem{QuestionID: fmt.Sprintf("synthetic-%d", i), QuestionType: judgespec.TypeSingleSessionUser, Question: "Which tea does the user like?", Answer: json.RawMessage(`"blue tea"`), QuestionDate: "2023/06/03 (Sat) 08:00", HaystackSessionIDs: []string{fmt.Sprintf("s%d", i)}, HaystackDates: []string{"2023/05/20 (Sat) 02:21"}, HaystackSessions: [][]lme.RawTurn{{{Role: "user", Content: "I like blue tea."}}}, AnswerSessionIDs: []string{fmt.Sprintf("s%d", i)}})
	}
	if err := lme.ImportAll(context.Background(), lme.ImportOptions{Items: items, Root: root, Secret: bytes.Repeat([]byte{1}, 32), Dataset: lme.PinnedDataset}); err != nil {
		t.Fatal(err)
	}
	var m lme.Manifest
	if _, err := readJSON(filepath.Join(root, "public", lme.ManifestFile), &m); err != nil {
		t.Fatal(err)
	}
	ids := slices.Clone(m.SampleIDs)
	writeTest(t, filepath.Join(dir, "exposure.json"), Exposure{Schema: "lme-exposure/1", CaseIDs: ids, PilotCases: ids[:2]})
	config := Config{BenchmarkRoot: root, ExposureFile: filepath.Join(dir, "exposure.json"), RunDir: filepath.Join(dir, "run"), LunaProfile: filepath.Join(dir, "luna.json"), LunaPriceTable: filepath.Join(dir, "luna-price.json"), JudgeProfile: filepath.Join(dir, "judge.json"), JudgePriceTable: filepath.Join(dir, "judge-price.json"), EmbedProfile: filepath.Join(dir, "embed.json"), RerankProfile: filepath.Join(dir, "rerank.json"), PromptFile: filepath.Join(dir, "prompt.txt"), FinancialProtocol: rundb.FinancialProtocol, P2MaxUSD: "1", RawMaxUSD: "1", HybridMaxUSD: "1", JudgeMaxUSD: "10", N: 2}
	writeTest(t, config.LunaProfile, map[string]any{"provider": "openai-compatible", "base_url": "http://127.0.0.1:1/v1", "model": "gpt-6-luna", "model_revision": "synthetic", "max_output_tokens": 16000, "schema_mode": "native", "reasoning_effort": "high", "api_key_env": "UNSET_SYNTHETIC_KEY"})
	writeTest(t, config.JudgeProfile, map[string]any{"provider": "anthropic", "model": "claude-haiku-5-5", "max_output_tokens": 16384, "reasoning_effort": "medium", "schema_mode": "native", "api_key_env": "UNSET_SYNTHETIC_JUDGE_KEY"})
	profile := func(path string) runner.Profile {
		s, e := runnerconfig.Read(path)
		if e != nil {
			t.Fatal(e)
		}
		b, e := runnerconfig.New(s, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "fake", true }})
		if e != nil {
			t.Fatal(e)
		}
		return b.Profile()
	}
	p := profile(config.LunaProfile)
	writeTest(t, config.LunaPriceTable, map[string]any{"version": "price-table/1", "entries": []any{map[string]any{"runner_profile_id": model.RunnerProfileDigest(p), "mode": "rates", "rates": map[string]int64{"input": 100000000000, "output": 500000000000, "cache_read": 100000000000, "cache_write": 100000000000}, "reserve": map[string]any{"pico_per_call": 20000000000, "applies_when": map[string]int{"max_input_bytes": 69632, "max_output_tokens": 16000}}}}})
	entry, err := pricetable.AnthropicEntryJSON(model.RunnerProfileDigest(profile(config.JudgeProfile)), "claude-haiku-5-5", 131072, 16384)
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, config.JudgePriceTable, map[string]any{"version": "price-table/2", "entries": []json.RawMessage{entry}})
	writeTest(t, config.EmbedProfile, map[string]string{"synthetic": "embedding"})
	writeTest(t, config.RerankProfile, map[string]string{"synthetic": "reranker"})
	if err = os.WriteFile(config.PromptFile, []byte("Extract facts with quoted evidence."), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	config.P2Concurrency = 1
	writeTest(t, path, config)
	pl, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return pl, path
}

type fakeModel struct {
	mu                 sync.Mutex
	t                  *testing.T
	profile            runner.Profile
	calls, p2, answers int
	agents             int
	unknown            bool
	unknownP2          bool
	duplicateJudgeOnce bool
	unsupportedJudge   bool
}

func (b *fakeModel) Profile() runner.Profile { return b.profile }
func (b *fakeModel) Generate(_ context.Context, r runner.Request) runner.Completion {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	one, zero, ten := int64(1), int64(0), int64(10)
	usage := runner.Usage{ProviderRequests: &one, InputTokens: &ten, OutputTokens: &ten, CacheReadTokens: &zero, CacheWriteTokens: &zero, CacheWrite1hTokens: &zero, Billing: &runner.BillingBasis{Certainty: runner.BillingChargeable, Evidence: runner.EvidenceStopOK}}
	var payload []byte
	if bytes.Contains(r.Schema, []byte("schema_version")) {
		b.p2++
		if b.unknownP2 {
			b.unknownP2 = false
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
		}
		var wire model.WireConversation
		if err := json.Unmarshal([]byte(r.Input), &wire); err != nil || len(wire.Events) == 0 {
			b.t.Fatal("invalid extraction input")
		}
		ev := wire.Events[0]
		item := extraction.ExtractionItem{LocalID: "i1", Statement: "User likes blue tea.", Basis: "reported", RecordKind: model.RecordFact, Actor: "user", Scope: extraction.ItemScope{Kind: "unknown"}, OccurredAt: extraction.ItemTime{Kind: extraction.TimeUnknown}, ValidFrom: extraction.ItemTime{Kind: extraction.TimeUnknown}, Evidence: []extraction.ItemEvidence{{Alias: ev.EventID, Quote: ev.Text}}}
		payload, _ = json.Marshal(extraction.ExtractionOutput{SchemaVersion: extraction.OutputSchemaVersion, Items: []extraction.ExtractionItem{item}})
	} else if bytes.Contains(r.Schema, []byte("verdict")) {
		if b.unsupportedJudge {
			return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeUnsupported, Usage: runner.Usage{ProviderRequests: &zero, Billing: &runner.BillingBasis{Certainty: runner.BillingFreeProven, Evidence: runner.EvidenceNoRequest}}}
		}
		if bytes.Contains([]byte(r.Input), []byte("lme-static-")) {
			b.t.Fatal("judge received cell identity")
		}
		payload = []byte(`{"verdict":"yes","explanation":"synthetic"}`)
		if b.duplicateJudgeOnce {
			payload = []byte(`{"verdict":"no","verdict":"yes"}`)
			b.duplicateJudgeOnce = false
		}
	} else if bytes.Contains(r.Schema, []byte(`"action"`)) {
		b.agents++
		if b.unknown {
			b.unknown = false
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
		}
		payload = []byte(`{"action":"final","query":"","handle":"","answer":"blue tea","abstained":false,"citations":["h1"]}`)
		if !bytes.Contains([]byte(r.Input), []byte("[h1]")) {
			payload = []byte(`{"action":"search_evidence","query":"blue tea","handle":"","answer":"","abstained":false,"citations":[]}`)
		}
	} else {
		b.answers++
		if b.unknown {
			b.unknown = false
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
		}
		var in struct {
			Context struct {
				Items []struct {
					ID string `json:"id"`
				} `json:"items"`
			} `json:"context"`
		}
		if err := json.Unmarshal([]byte(r.Input), &in); err != nil || len(in.Context.Items) == 0 {
			b.t.Fatal("empty synthetic context")
		}
		payload, _ = json.Marshal(answer.Output{Answer: "blue tea", Citations: []string{in.Context.Items[0].ID}})
	}
	return runner.Completion{Status: runner.StatusOK, Content: payload, Usage: usage}
}
func adapters(t *testing.T, p *Plan) (Adapters, *fakeModel, *fakeModel) {
	l, j := &fakeModel{t: t, profile: p.profile}, &fakeModel{t: t, profile: p.judgeProfile}
	return Adapters{Luna: l, Judge: j, Embed: embedfake.New(), Rerank: rerankfake.New()}, l, j
}

func TestDevPipelineAndCompletedReplay(t *testing.T) {
	p, _ := fixture(t)
	a, l, j := adapters(t, p)
	r, err := p.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l.p2 != 2 || l.answers != 4 || j.calls != 4 || r.P2Holes != 0 {
		t.Fatalf("p2=%d answers=%d judge=%d holes=%d", l.p2, l.answers, j.calls, r.P2Holes)
	}
	for _, cell := range []string{static.Raw, static.Hybrid} {
		cr := r.Cells[cell]
		if cr.Correct != 2 || cr.Denominator != 2 || cr.TokensPerCorrect == nil || *cr.TokensPerCorrect != 20 {
			t.Fatalf("%s: %+v", cell, cr)
		}
	}
	beforeL := moneyJournal(t, p)
	// Reproduce interruption after money settlement but before final report publication.
	if err = os.Remove(filepath.Join(p.Config.RunDir, "REPORT.json")); err != nil {
		t.Fatal(err)
	}
	r2, err := p.Run(context.Background(), a, nil)
	if err != nil || !reflect.DeepEqual(r, r2) || l.calls != 6 || j.calls != 4 {
		t.Fatalf("replay: %+v %v calls=%d/%d", r2, err, l.calls, j.calls)
	}
	afterL := moneyJournal(t, p)
	if !bytes.Equal(beforeL, afterL) {
		t.Fatal("replay changed money")
	}
	if scopeMoney(t, p, static.Raw) != r.Cells[static.Raw].Money || scopeMoney(t, p, static.Hybrid) != r.Cells[static.Hybrid].Money || scopeMoney(t, p, "judge") != r.JudgeMoney {
		t.Fatal("report differs from local journals")
	}

}

func TestInterruptedP2ResumesWithoutPayingForTheAcceptedWindowAgain(t *testing.T) {
	p, _ := fixture(t)
	a, l, j := adapters(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := p.Run(ctx, a, func(stage string, n int) {
		if stage == "p2" && n == 1 {
			cancel()
		}
	}); err == nil {
		t.Fatal("cancelled run succeeded")
	}
	if l.p2 != 1 || j.calls != 0 {
		t.Fatalf("unexpected calls %d/%d", l.p2, j.calls)
	}
	if _, err := p.Run(context.Background(), a, nil); err != nil {
		t.Fatal(err)
	}
	if l.p2 != 2 || l.answers != 4 || j.calls != 4 {
		t.Fatalf("resume repeated calls p2=%d answers=%d judge=%d", l.p2, l.answers, j.calls)
	}
}

func TestInterruptedJudgeResumesTheUnjudgedRemainder(t *testing.T) {
	p, _ := fixture(t)
	a, l, j := adapters(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := p.Run(ctx, a, func(stage string, n int) {
		if stage == "judge" && n == 1 {
			cancel()
		}
	}); err == nil {
		t.Fatal("cancelled judge succeeded")
	}
	if j.calls != 1 {
		t.Fatalf("judged calls=%d", j.calls)
	}
	if _, err := os.Stat(filepath.Join(p.Config.RunDir, "REPORT.json")); !os.IsNotExist(err) {
		t.Fatal("cancelled judge published a completed report")
	}
	r, err := p.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if j.calls != 4 || l.p2 != 2 || l.answers != 4 {
		t.Fatalf("resume repeated calls p2=%d answers=%d judge=%d", l.p2, l.answers, j.calls)
	}
	for _, cr := range r.Cells {
		if cr.Correct != 2 || cr.Denominator != 2 {
			t.Fatalf("incomplete judgment %+v", cr)
		}
	}
}

func TestUnknownAnswerKeepsReserveAndFullDenominator(t *testing.T) {
	p, _ := fixture(t)
	a, l, j := adapters(t, p)
	l.unknown = true
	r, err := p.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	cr := r.Cells[static.Raw]
	if cr.Correct != 1 || cr.Denominator != 2 || cr.Money.UnknownReservePico == 0 || len(cr.NonFinal) == 0 || cr.TokensPerCorrect != nil || j.calls != 3 {
		t.Fatalf("unknown result: %+v judge=%d", cr, j.calls)
	}
	if actual := scopeMoney(t, p, static.Raw); actual != cr.Money {
		t.Fatalf("unknown released: %+v", actual)
	}

}

func TestJudgeDoesNotAcceptDuplicateVerdictFields(t *testing.T) {
	p, _ := fixture(t)
	a, _, j := adapters(t, p)
	j.duplicateJudgeOnce = true
	r, err := p.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if j.calls != 5 {
		t.Fatalf("malformed verdict was accepted instead of retried: calls=%d", j.calls)
	}
	for _, cr := range r.Cells {
		if cr.Correct != 2 || cr.Denominator != 2 {
			t.Fatalf("judge result %+v", cr)
		}
	}
}

func TestEstimateAndExposureAreOffline(t *testing.T) {
	p, path := fixture(t)
	e, err := p.Estimate()
	if err != nil {
		t.Fatal(err)
	}
	if e.EvalCases != 497 || e.EvalCells != 4 || e.EvalAnswerCallsPerCase != 14 || e.FinancialProtocol != rundb.FinancialProtocol || len(e.Stages) != 4 {
		t.Fatalf("estimate %+v", e)
	}
	for _, f := range []string{p.Config.RunDir} {
		if _, err = os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("dry read wrote %s", f)
		}
	}
	for _, c := range p.cases {
		if c.Binding.CaseID == "" {
			t.Fatal("missing selected case")
		}
	}
	// Gold changes must change the plan identity, even though selection ignores gold.
	b, err := os.ReadFile(filepath.Join(p.Config.BenchmarkRoot, "private", lme.PrivateMapFile))
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.ReplaceAll(b, []byte("blue tea"), []byte("green tea"))
	os.WriteFile(filepath.Join(p.Config.BenchmarkRoot, "private", lme.PrivateMapFile), b, 0600)
	q, err := Load(path)
	if err != nil || q.ID == p.ID {
		t.Fatalf("reference pin unchanged: %v", err)
	}
}

func TestSelectionUsesPilotOnlyAndCoversStrata(t *testing.T) {
	labels := map[string]lme.PrivateRow{}
	var exposed []string
	for i := 0; i < 53; i++ {
		id := fmt.Sprintf("case-%d", i)
		labels[id] = lme.PrivateRow{CaseID: id, QuestionType: fmt.Sprintf("type-%d", i%6), Abstention: i%11 == 0}
		if i < 50 {
			exposed = append(exposed, id)
		}
	}
	ids, err := selectCases(exposed, labels, 40, "seed")
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(exposed)
	again, _ := selectCases(exposed, labels, 40, "seed")
	if !slices.Equal(ids, again) {
		t.Fatal("selection depends on input order")
	}
	strata := map[string]bool{}
	for _, id := range ids {
		r := labels[id]
		k := r.QuestionType
		if r.Abstention {
			k = "abstention"
		}
		strata[k] = true
		if !slices.Contains(exposed, id) {
			t.Fatal("selected fresh/dev3 case")
		}
	}
	if len(strata) != 7 {
		t.Fatalf("strata=%d", len(strata))
	}
}

func TestIndependentStageCapsDoNotShareGlobalCredit(t *testing.T) {
	p, path := fixture(t)
	p.Config.P2MaxUSD, p.Config.RawMaxUSD, p.Config.HybridMaxUSD = "40", "40", "40"
	writeTest(t, path, p.Config)
	var err error
	p, err = Load(path)
	if err != nil {
		t.Fatalf("stage caps must be checked by ledger admission: %v", err)
	}
	a, l, j := adapters(t, p)
	if _, err := p.Run(context.Background(), a, nil); err != nil || l.calls != 6 || j.calls != 4 {
		t.Fatalf("independent caps err=%v calls=%d/%d", err, l.calls, j.calls)
	}
}

func TestFinancialProtocolMustBeExplicit(t *testing.T) {
	_, path := fixture(t)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err = json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	delete(c, "FinancialProtocol")
	writeTest(t, path, c)
	if _, err = Load(path); err == nil || !strings.Contains(err.Error(), "FinancialProtocol") {
		t.Fatalf("missing protocol accepted: %v", err)
	}
}

type parallelP2 struct {
	runner.Backend
	entered chan struct{}
	release chan struct{}
}

func (b parallelP2) Generate(ctx context.Context, r runner.Request) runner.Completion {
	if bytes.Contains(r.Schema, []byte("schema_version")) {
		b.entered <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
			return runner.Completion{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
		}
	}
	return b.Backend.Generate(ctx, r)
}

func TestP2RunsIndependentCasesInParallelBeforeSerialIndexes(t *testing.T) {
	p, _ := fixture(t)
	p.Config.P2Concurrency = 2
	a, _, _ := adapters(t, p)
	be := parallelP2{Backend: a.Luna, entered: make(chan struct{}, 2), release: make(chan struct{})}
	a.Luna = be
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := p.Run(ctx, a, nil); done <- err }()
	for i := 0; i < 2; i++ {
		select {
		case <-be.entered:
		case err := <-done:
			t.Fatalf("pipeline ended before both P2 workers entered: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("P2 workers did not overlap")
		}
	}
	close(be.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func moneyJournal(t *testing.T, p *Plan) []byte {
	t.Helper()
	d, e := rundb.OpenReadOnly(p.Config.RunDir)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	var b bytes.Buffer
	if e = d.ExportLedger(&b); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
func scopeMoney(t *testing.T, p *Plan, cell string) rundb.Exposure {
	t.Helper()
	d, e := rundb.OpenReadOnly(p.Config.RunDir)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	v, e := d.Exposure(string(p.ID) + ":" + cell)
	if e != nil {
		t.Fatal(e)
	}
	return v
}

func TestRetiredFinancialConfigAndRunRefuseBeforeWrites(t *testing.T) {
	_, path := fixture(t)
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		t.Fatal("config")
	}
	for _, field := range []string{"LMELedger", "AnthropicLedger", "LMERemainingUSD"} {
		fields[field] = "retired"
		writeTest(t, path, fields)
		if _, e := Load(path); e == nil || !strings.Contains(e.Error(), "retired allocation/funding") {
			t.Fatalf("%s: %v", field, e)
		}
		delete(fields, field)
	}
	for _, kind := range []string{"base", "agents", "judge"} {
		t.Run(kind, func(t *testing.T) {
			p, path := fixture(t)
			a, l, j := adapters(t, p)
			if kind != "base" {
				if _, e := p.Run(context.Background(), a, nil); e != nil {
					t.Fatal(e)
				}
				cfg := filepath.Join(filepath.Dir(path), "archive-child.json")
				if kind == "agents" {
					followupConfig(t, path, cfg)
				} else {
					writeTest(t, cfg, Config{FinancialProtocol: rundb.FinancialProtocol, ParentConfig: path, RunDir: "judge-child", JudgeOnly: true, JudgeMaxUSD: "10"})
				}
				var e error
				p, e = Load(cfg)
				if e != nil {
					t.Fatal(e)
				}
			}
			if e := os.MkdirAll(p.Config.RunDir, 0700); e != nil {
				t.Fatal(e)
			}
			sqlBytes, e := os.ReadFile("../../g3/rundb/testdata/evalkit-8d5fdeb.sql")
			if e != nil {
				t.Fatal(e)
			}
			dbPath := filepath.Join(p.Config.RunDir, "run.db")
			db, e := sql.Open("sqlite", dbPath)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = db.Exec(string(sqlBytes)); e != nil {
				t.Fatal(e)
			}
			if e = db.Close(); e != nil {
				t.Fatal(e)
			}
			before, e := os.ReadFile(dbPath)
			if e != nil {
				t.Fatal(e)
			}
			calls := l.calls + j.calls
			if _, e := p.Run(context.Background(), a, nil); e == nil || !strings.Contains(e.Error(), "financial protocol") {
				t.Fatalf("archive accepted: %v", e)
			}
			after, e := os.ReadFile(dbPath)
			if e != nil || !bytes.Equal(before, after) || l.calls+j.calls != calls {
				t.Fatal("archive or paid work changed", e)
			}
			for _, name := range []string{"PLAN.sha256", "REPORT.json", "run.db-wal", "run.db-shm", "run.db-journal"} {
				if _, e := os.Stat(filepath.Join(p.Config.RunDir, name)); !os.IsNotExist(e) {
					t.Fatalf("archive created %s: %v", name, e)
				}
			}
		})
	}
}
