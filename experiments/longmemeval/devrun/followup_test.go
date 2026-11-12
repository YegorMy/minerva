package devrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/longmemeval/static"
)

func followupConfig(t *testing.T, parent, path string) string {
	t.Helper()
	config := Config{ParentConfig: parent, RunDir: filepath.Join(filepath.Dir(path), "followup"), LMERemainingUSD: "35.82", AgentRawMaxUSD: "1", AgentDrillMaxUSD: "1", JudgeMaxUSD: "10"}
	writeTest(t, path, config)
	return path
}

func TestFollowupReusesParentPinsAndCarriesCostsOnce(t *testing.T) {
	parent, path := fixture(t)
	a, l, j := adapters(t, parent)
	l.unknownP2 = true
	original, err := parent.Run(context.Background(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if original.P2Holes != 1 || original.P2Money.UnknownReservePico == 0 {
		t.Fatal("synthetic parent must include an unknown P2 window")
	}
	files := map[string][]byte{}
	for _, f := range []string{parent.Config.LMELedger, parent.Config.AnthropicLedger, filepath.Join(parent.Config.RunDir, "PLAN.sha256"), filepath.Join(parent.Config.RunDir, "REPORT.json"), filepath.Join(parent.Config.RunDir, "run.db")} {
		files[f], err = os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := followupConfig(t, path, filepath.Join(filepath.Dir(path), "agents.json"))
	p, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID == parent.ID || p.parent.ID != parent.ID {
		t.Fatal("follow-up did not bind parent")
	}
	views, err := p.reusedCases(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	for _, cell := range []string{agentRawCell, agentDrillCell} {
		if len(views[cell]) != 2 {
			t.Fatalf("%s cases=%d", cell, len(views[cell]))
		}
		for _, c := range views[cell] {
			if c.Binding.StorePath != filepath.Join(parent.Config.RunDir, "stores", c.Question.CaseID) {
				t.Fatal("follow-up made a new store")
			}
		}
	}
	if l.p2 != 2 || l.answers != 4 || j.calls != 4 {
		t.Fatalf("loader paid: %d/%d/%d", l.p2, l.answers, j.calls)
	}
	for f, before := range files {
		after, e := os.ReadFile(f)
		if e != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("loader changed parent artifact %s: %v", filepath.Base(f), e)
		}
	}
	if _, err = os.Stat(p.Config.RunDir); !os.IsNotExist(err) {
		t.Fatal("read-only loader created a follow-up directory")
	}
	est, err := p.Estimate()
	if err != nil {
		t.Fatal(err)
	}
	if len(est.Stages) != 3 || est.Stages["p2"].Calls != 0 || est.ParentPlanID != string(parent.ID) || est.Stages[agentRawCell].Calls != 12 {
		t.Fatalf("follow-up estimate %+v", est)
	}
	cur := Report{PlanID: string(p.ID), Cases: 2, Cells: map[string]CellReport{agentRawCell: {Correct: 1, Denominator: 2, Money: rundb.Exposure{SettledPico: 5}}, agentDrillCell: {Correct: 2, Denominator: 2, Money: rundb.Exposure{SettledPico: 7}}}, JudgeMoney: rundb.Exposure{SettledPico: 11}}
	merged, err := mergeFollowup(original, cur)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Cells) != 4 || merged.ParentPlanID != original.PlanID || merged.P2Money != original.P2Money || merged.P2Holes != 1 || merged.JudgeMoney.SettledPico != original.JudgeMoney.SettledPico+11 || !reflect.DeepEqual(merged.Cells[static.Raw], original.Cells[static.Raw]) {
		t.Fatalf("inherited report changed or charged twice: %+v", merged)
	}
}

func TestFollowupRequiresCompletedParentAndSameDenominator(t *testing.T) {
	parent, path := fixture(t)
	cfg := followupConfig(t, path, filepath.Join(filepath.Dir(path), "agents.json"))
	if _, err := Load(cfg); err == nil {
		t.Fatal("unfinished parent accepted")
	}
	if _, err := mergeFollowup(Report{Cases: 2, Cells: map[string]CellReport{static.Raw: {Denominator: 2}, static.Hybrid: {Denominator: 2}}}, Report{Cases: 2, Cells: map[string]CellReport{agentRawCell: {Denominator: 1}, agentDrillCell: {Denominator: 2}}}); err == nil {
		t.Fatal("changed denominator accepted")
	}
	if _, err := os.Stat(parent.Config.RunDir); !os.IsNotExist(err) {
		t.Fatal("failed load wrote parent")
	}
}

func TestFollowupRunsOnlyNewCellsAndReplaysWithoutCharges(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "finals", true: "unknown reserve"}[unknown], func(t *testing.T) {
			parent, path := fixture(t)
			a, l, j := adapters(t, parent)
			original, err := parent.Run(context.Background(), a, nil)
			if err != nil {
				t.Fatal(err)
			}
			oldReport, _ := os.ReadFile(filepath.Join(parent.Config.RunDir, "REPORT.json"))
			p, err := Load(followupConfig(t, path, filepath.Join(filepath.Dir(path), "agents.json")))
			if err != nil {
				t.Fatal(err)
			}
			l.unknown = unknown
			ctx, cancel := context.WithCancel(context.Background())
			// Interruption after one new judgment is durable must not publish a report.
			_, err = p.Run(ctx, a, func(stage string, _ int) {
				if stage == "judge" {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation: %v", err)
			}
			if _, err = os.Stat(filepath.Join(p.Config.RunDir, "REPORT.json")); !os.IsNotExist(err) {
				t.Fatal("interrupted follow-up published a report")
			}
			r, err := p.Run(context.Background(), a, nil)
			if err != nil {
				t.Fatal(err)
			}
			wantJudge, wantCorrect := 8, 2
			if unknown {
				wantJudge, wantCorrect = 7, 1
			}
			if l.p2 != 2 || l.answers != 4 || l.agents != 4 || j.calls != wantJudge || len(r.Cells) != 4 || r.Cells[agentRawCell].Correct != wantCorrect || r.Cells[agentRawCell].Denominator != 2 || r.ParentPlanID != original.PlanID {
				t.Fatalf("calls p2/static/agent/judge=%d/%d/%d/%d; report=%+v", l.p2, l.answers, l.agents, j.calls, r)
			}
			if unknown && (r.Cells[agentRawCell].Money.UnknownReservePico == 0 || r.Cells[agentRawCell].NonFinal["unknown"] != 1 || r.Cells[agentRawCell].TokensPerCorrect != nil) {
				t.Fatal("unknown reserve or denominator lost")
			}
			for _, cell := range []string{static.Raw, static.Hybrid} {
				if !reflect.DeepEqual(r.Cells[cell], original.Cells[cell]) {
					t.Fatal("inherited cell changed")
				}
			}
			committed, err := rundb.CommittedPico(p.Config.LMELedger)
			if err != nil || committed != r.P2Money.Total()+r.Cells[static.Raw].Money.Total()+r.Cells[static.Hybrid].Money.Total()+r.Cells[agentRawCell].Money.Total()+r.Cells[agentDrillCell].Money.Total() {
				t.Fatalf("LME charged twice: %d %v", committed, err)
			}
			judgeCommitted, err := rundb.CommittedPico(p.Config.AnthropicLedger)
			if err != nil || judgeCommitted != r.JudgeMoney.Total() {
				t.Fatalf("judge charged twice: %d %v", judgeCommitted, err)
			}
			beforeL, _ := os.ReadFile(p.Config.LMELedger)
			beforeJ, _ := os.ReadFile(p.Config.AnthropicLedger)
			// Also cover settlement committed before REPORT.json publication.
			if err = os.Remove(filepath.Join(p.Config.RunDir, "REPORT.json")); err != nil {
				t.Fatal(err)
			}
			beforeCalls := l.calls + j.calls
			replayed, err := p.Run(context.Background(), a, nil)
			if err != nil || !reflect.DeepEqual(replayed, r) || l.calls+j.calls != beforeCalls {
				t.Fatalf("replay paid or changed result: %v", err)
			}
			afterL, _ := os.ReadFile(p.Config.LMELedger)
			afterJ, _ := os.ReadFile(p.Config.AnthropicLedger)
			afterParent, _ := os.ReadFile(filepath.Join(parent.Config.RunDir, "REPORT.json"))
			if !reflect.DeepEqual(beforeL, afterL) || !reflect.DeepEqual(beforeJ, afterJ) || !reflect.DeepEqual(oldReport, afterParent) {
				t.Fatal("replay changed money or parent report")
			}
			db, err := rundb.OpenReadOnly(p.Config.RunDir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, cell := range []string{"p2", static.Raw, static.Hybrid} {
				tasks, err := db.Tasks(string(p.ID) + ":" + cell)
				if err != nil || len(tasks) != 0 {
					t.Fatal("follow-up scheduled an inherited task")
				}
			}
		})
	}
}

func TestFollowupCreditRefusesBothCellsBeforePaidWork(t *testing.T) {
	parent, path := fixture(t)
	a, l, j := adapters(t, parent)
	if _, err := parent.Run(context.Background(), a, nil); err != nil {
		t.Fatal(err)
	}
	cfg := followupConfig(t, path, filepath.Join(filepath.Dir(path), "agents.json"))
	var c Config
	if _, err := readJSON(cfg, &c); err != nil {
		t.Fatal(err)
	}
	c.LMERemainingUSD, c.AgentRawMaxUSD, c.AgentDrillMaxUSD = "60", "40", "40"
	writeTest(t, cfg, c)
	p, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before := l.calls + j.calls
	if _, err = p.Run(context.Background(), a, nil); ident.CodeOf(err) != ident.CodeBudget || l.calls+j.calls != before {
		t.Fatalf("global cap admitted new calls: %v", err)
	}
}
