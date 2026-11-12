package devrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/longmemeval/static"
)

func TestJudgeRecoveryUsesSavedFinalsAndFeedsTheAgentFollowup(t *testing.T) {
	base, path := fixture(t)
	a, luna, judge := adapters(t, base)
	luna.unknownP2, judge.unsupportedJudge = true, true
	old, err := base.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if old.Cells[static.Raw].NonFinal["judge_failed"] != 2 || old.JudgeMoney.Total() != 0 || old.P2Holes != 1 {
		t.Fatal("bad parent fixture")
	}
	before := map[string][]byte{}
	for _, f := range []string{base.Config.LMELedger, filepath.Join(base.Config.RunDir, "PLAN.sha256"), filepath.Join(base.Config.RunDir, "REPORT.json"), filepath.Join(base.Config.RunDir, "run.db")} {
		before[f], err = os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(filepath.Dir(path), "judge-only.json")
	writeTest(t, cfg, Config{ParentConfig: path, RunDir: "judge-only", JudgeOnly: true, JudgeMaxUSD: "10"})
	p, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	est, err := p.Estimate()
	if err != nil || len(est.Stages) != 1 || est.Stages["judge"].Calls != 4 {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	judge.unsupportedJudge = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err = p.Run(ctx, Adapters{Judge: judge}, func(stage string, _ int) {
		if stage == "judge" {
			cancel()
		}
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err = os.Stat(filepath.Join(p.Config.RunDir, "REPORT.json")); !os.IsNotExist(err) {
		t.Fatal("cancel published a report")
	}
	r, err := p.Run(context.Background(), Adapters{Judge: judge}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if luna.p2 != 2 || luna.answers != 4 || luna.agents != 0 || judge.calls != 8 || r.P2Money != old.P2Money || r.P2Holes != old.P2Holes || r.ParentPlanID != old.PlanID {
		t.Fatalf("new work or lost inheritance: %+v", r)
	}
	for _, cell := range []string{static.Raw, static.Hybrid} {
		cr, previous := r.Cells[cell], old.Cells[cell]
		if cr.Correct != 2 || cr.Denominator != 2 || len(cr.NonFinal) != 0 || cr.Money != previous.Money || cr.InputTokens != previous.InputTokens || cr.OutputTokens != previous.OutputTokens || cr.TokensPerCorrect == nil || *cr.TokensPerCorrect != 20 {
			t.Fatalf("%s: %+v", cell, cr)
		}
	}
	for f, body := range before {
		after, e := os.ReadFile(f)
		if e != nil || !reflect.DeepEqual(body, after) {
			t.Fatalf("parent/LME ledger changed: %s %v", filepath.Base(f), e)
		}
	}
	committed, err := rundb.CommittedPico(p.Config.AnthropicLedger)
	if err != nil || committed != r.JudgeMoney.Total() {
		t.Fatalf("judge charged twice: %d %v", committed, err)
	}
	ledger, _ := os.ReadFile(p.Config.AnthropicLedger)
	if err = os.Remove(filepath.Join(p.Config.RunDir, "REPORT.json")); err != nil {
		t.Fatal(err)
	}
	replayed, err := p.Run(context.Background(), Adapters{Judge: judge}, nil)
	after, _ := os.ReadFile(p.Config.AnthropicLedger)
	if err != nil || judge.calls != 8 || !reflect.DeepEqual(r, replayed) || !reflect.DeepEqual(ledger, after) {
		t.Fatalf("replay paid: %v", err)
	}
	// The agent phase inherits corrected static scores but still opens the original stores/journal.
	agentCfg := followupConfig(t, path, filepath.Join(filepath.Dir(path), "agents-after-judge.json"))
	var agentConfig Config
	if _, err = readJSON(agentCfg, &agentConfig); err != nil {
		t.Fatal(err)
	}
	agentConfig.StaticJudgeReport = filepath.Join(p.Config.RunDir, "REPORT.json")
	correctPath := agentConfig.StaticJudgeReport
	wrong := r
	wrong.Cells = map[string]CellReport{}
	for cell, cr := range r.Cells {
		wrong.Cells[cell] = cr
	}
	cr := wrong.Cells[static.Raw]
	cr.InputTokens++
	wrong.Cells[static.Raw] = cr
	agentConfig.StaticJudgeReport = filepath.Join(filepath.Dir(path), "wrong-report.json")
	writeTest(t, agentConfig.StaticJudgeReport, wrong)
	writeTest(t, agentCfg, agentConfig)
	if _, err = Load(agentCfg); err == nil {
		t.Fatal("corrected report changed base answer usage")
	}
	agentConfig.StaticJudgeReport = correctPath
	writeTest(t, agentCfg, agentConfig)
	agents, err := Load(agentCfg)
	if err != nil {
		t.Fatal(err)
	}
	four, err := agents.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(four.Cells) != 4 || four.ParentPlanID != r.PlanID || luna.p2 != 2 || luna.answers != 4 || judge.calls != 12 || !reflect.DeepEqual(four.Cells[static.Raw], r.Cells[static.Raw]) || !reflect.DeepEqual(four.Cells[static.Hybrid], r.Cells[static.Hybrid]) {
		t.Fatal("agent phase lost repaired scores or repeated old work")
	}
	committed, err = rundb.CommittedPico(p.Config.AnthropicLedger)
	if err != nil || committed != four.JudgeMoney.Total() {
		t.Fatal("agent phase rebooked inherited judge money")
	}
}

func TestJudgeRecoveryRetainsNonFinalAnswersInTheDenominator(t *testing.T) {
	base, path := fixture(t)
	a, luna, judge := adapters(t, base)
	luna.unknown, judge.unsupportedJudge = true, true
	if _, err := base.Run(context.Background(), a, nil); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(filepath.Dir(path), "judge-only.json")
	writeTest(t, cfg, Config{ParentConfig: path, RunDir: "judge-only", JudgeOnly: true, JudgeMaxUSD: "10"})
	p, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	judge.unsupportedJudge = false
	r, err := p.Run(context.Background(), Adapters{Judge: judge}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cr := r.Cells[static.Raw]
	if cr.Correct != 1 || cr.Denominator != 2 || cr.NonFinal["unknown"] != 1 || cr.NonFinal["judge_failed"] != 0 || cr.TokensPerCorrect != nil || cr.Money.UnknownReservePico == 0 || judge.calls != 6 {
		t.Fatalf("non-final lost: %+v judge=%d", cr, judge.calls)
	}
}
