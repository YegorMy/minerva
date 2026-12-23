package devrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armdb"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/longmemeval/static"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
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
	if err := checkRunProtocol(p.Config.RunDir); err != nil {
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
	s, err := p.openStage(db, "judge", p.judgeCap, 6*len(p.cases), 3)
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
	return p.saveFollowup(rep)
}

// saveFollowup writes a report; every attempt was already accounted in its own transaction.
func (p *Plan) saveFollowup(rep Report) (Report, error) {
	rep.FinancialProtocol = rundb.FinancialProtocol
	b, _ := json.Marshal(rep)
	return rep, artifact.WriteFileSync(filepath.Join(p.Config.RunDir, "REPORT.json"), b)
}

func (p *Plan) estimateJudgeFollowup() (Estimate, error) {
	e := Estimate{FinancialProtocol: rundb.FinancialProtocol, PlanID: string(p.ID), ParentPlanID: p.inherited.PlanID, Cases: len(p.cases), Stages: map[string]StageEstimate{}, Assumptions: "judge-only recovery; saved final answers; uncached input UTF-8 bytes/4 plus framing, output 256 tokens; reserves allow 3 protocol attempts; inherited P2/answers/judge committed once; no P2, answer, embedding or rerank calls"}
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
	e.InheritedLMEUSD, e.DevLMEEstimateUSD = rundb.USD(inherited), rundb.USD(inherited)
	e.InheritedJudgeUSD, e.DevJudgeEstimateUSD = rundb.USD(p.inherited.JudgeMoney.Total()), rundb.USD(p.inherited.JudgeMoney.Total()+cost)
	e.Stages["judge"] = StageEstimate{Calls: calls, EstimatedUSD: rundb.USD(cost), ReserveUpperUSD: rundb.USD(int64(calls) * 3 * reserve), CapUSD: rundb.USD(p.judgeCap)}
	return e, nil
}
