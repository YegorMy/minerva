package devrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armdb"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/longmemeval/static"
	"aluna/minerva/runner"
	"aluna/minerva/runner/anthropic"
)

func (p *Plan) inheritedJudgeRows() ([]static.JudgeRow, error) {
	base := p.parent
	db, err := rundb.OpenReadOnly(base.Config.RunDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	refs := map[string]static.Reference{}
	for _, c := range p.cases {
		refs[c.Question.CaseID] = static.Reference{Question: c.Question, Label: c.Label}
	}
	var rows []static.JudgeRow
	for _, cell := range []string{static.Raw, static.Hybrid} {
		var parents []armdb.ParentSpec
		for _, c := range p.cases {
			parents = append(parents, armdb.ParentSpec{Task: arm.TaskKey{CaseID: c.Question.CaseID, Cell: cell}, QID: c.Question.CaseID})
		}
		one, err := static.PrepareJudges(db, string(base.ID)+":"+cell, parents, refs, []byte(p.ID))
		if err != nil {
			return nil, err
		}
		rows = append(rows, one...)
	}
	return rows, nil
}

func (p *Plan) runJudgeFollowup(ctx context.Context, judge runner.Backend, progress func(string, int), rep Report) (Report, error) {
	if err := os.MkdirAll(p.Config.RunDir, 0700); err != nil {
		return rep, err
	}
	if err := immutable(filepath.Join(p.Config.RunDir, "PLAN.sha256"), []byte(p.ID)); err != nil {
		return rep, err
	}
	if b, err := os.ReadFile(filepath.Join(p.Config.RunDir, "REPORT.json")); err == nil {
		err = json.Unmarshal(b, &rep)
		return rep, err
	}
	rows, err := p.inheritedJudgeRows()
	if err != nil {
		return rep, err
	}
	db, err := rundb.Open(p.Config.RunDir)
	if err != nil {
		return rep, err
	}
	defer db.Close()
	s, err := p.fund(db, "judge", p.judgeCap, 6*len(p.cases), 3, rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: p.Config.AnthropicLedger})
	if err != nil {
		return rep, err
	}
	if err = db.Lease(s.scope, "lme-dev", time.Hour, time.Now()); err != nil {
		return rep, err
	}
	if _, err = db.RecoverRunning(time.Now()); err != nil {
		return rep, err
	}
	for cell, cr := range p.inherited.Cells {
		cr.Correct, cr.TokensPerCorrect = 0, nil
		cr.NonFinal = map[string]int{}
		rep.Cells[cell] = cr
	}
	for _, r := range rows {
		if r.Request == nil {
			rep.Cells[r.Parent.Task.Cell].NonFinal[r.Outcome]++
		}
	}
	if err = p.runJudges(ctx, db, s, judge, rows, &rep, progress); err != nil {
		return rep, err
	}
	if err = ctx.Err(); err != nil {
		return rep, err
	}
	rep.ParentPlanID = p.inherited.PlanID
	rep.P2Money, rep.P2Holes = p.inherited.P2Money, p.inherited.P2Holes
	rep.JudgeMoney.SettledPico += p.inherited.JudgeMoney.SettledPico
	rep.JudgeMoney.UnknownReservePico += p.inherited.JudgeMoney.UnknownReservePico
	rep.JudgeMoney.OpenReservePico += p.inherited.JudgeMoney.OpenReservePico
	tokensPerCorrect(&rep)
	return p.settleFollowup(db, []stage{s}, rep)
}

func (p *Plan) settleFollowup(db *rundb.DB, stages []stage, rep Report) (Report, error) {
	b, _ := json.Marshal(rep)
	reportSHA := string(ident.HashBytes(b))
	for _, s := range stages {
		res, err := db.Settle(s.scope, time.Now())
		if err != nil {
			return rep, err
		}
		f, _ := s.allocation.Funding.Resolve()
		if err = rundb.SettleAllocation(res, f, reportSHA, time.Now()); err != nil {
			return rep, err
		}
	}
	return rep, artifact.WriteFileSync(filepath.Join(p.Config.RunDir, "REPORT.json"), b)
}

func (p *Plan) estimateJudgeFollowup() (Estimate, error) {
	e := Estimate{PlanID: string(p.ID), ParentPlanID: p.inherited.PlanID, Cases: len(p.cases), Stages: map[string]StageEstimate{}, Assumptions: "judge-only recovery; saved final answers; uncached input UTF-8 bytes/4 plus framing, output 256 tokens; reserves allow 3 protocol attempts; inherited P2/answers/judge committed once; no P2, answer, embedding or rerank calls"}
	rows, err := p.inheritedJudgeRows()
	if err != nil {
		return e, err
	}
	reserve, err := p.judgePrice.AnthropicReserve(p.judgeProfile, runner.Request{Limits: p.judgeLimits()})
	if err != nil {
		return e, err
	}
	var cost int64
	calls := 0
	for _, r := range rows {
		if r.Request == nil {
			continue
		}
		if p.judgeProfile.Kind == anthropic.Kind && p.judgeProfile.JSONSchemaMode == runner.SchemaModeNative {
			if _, err := anthropic.WireSchema(r.Request.Schema); err != nil {
				return e, err
			}
		}
		one, err := estimatedCost(p.judgePrice, p.judgeProfile, (len(r.Request.Input)+len(r.Request.Instructions)+len(r.Request.Schema)+4096+3)/4, 256)
		if err != nil {
			return e, err
		}
		cost += one
		calls++
	}
	inherited := p.inherited.P2Money.Total()
	for _, cr := range p.inherited.Cells {
		inherited += cr.Money.Total()
	}
	spent, err := rundb.CommittedPico(p.Config.AnthropicLedger)
	if err != nil {
		return e, err
	}
	e.InheritedLMEUSD, e.DevLMEEstimateUSD = rundb.USD(inherited), rundb.USD(inherited)
	e.InheritedJudgeUSD, e.DevJudgeEstimateUSD = rundb.USD(p.inherited.JudgeMoney.Total()), rundb.USD(p.inherited.JudgeMoney.Total()+cost)
	e.AnthropicRemainingUSD = rundb.USD(max(int64(0), rundb.AnthropicTotalCapPico-spent))
	lmeSpent, err := rundb.CommittedPico(p.Config.LMELedger)
	if err != nil {
		return e, err
	}
	e.LMERemainingUSD = rundb.USD(max(int64(0), p.lmeTotal-lmeSpent))
	e.Stages["judge"] = StageEstimate{Calls: calls, EstimatedUSD: rundb.USD(cost), ReserveUpperUSD: rundb.USD(int64(calls) * 3 * reserve), CapUSD: rundb.USD(p.judgeCap)}
	return e, nil
}
