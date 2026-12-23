package report

import (
	"math"
	"sort"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/store"
)

func drift(w string) error { return ident.Fail(ident.CodeIdentityDrift, w) }

// calibrated: the gate passed for this final judge on exactly this plan's sealed O2 sample.
func calibrated(snap ExecutionSnapshot, sample ident.SHA256) bool {
	c := snap.Calibration
	return c.Gate.Passed && c.Status == "calibrated" && c.FinalJudge == snap.ExpectedJudgeID && snap.ExpectedJudgeID != "" && sample != "" && c.SampleID == sample
}

// Stage names every cell must have measured for a full cost: extraction (memory and hybrid
// only), index and retrieval. A missing measurement is unknown, never a known zero.
const (
	StageExtraction = "extraction"
	StageIndex      = "index"
	StageRetrieval  = "retrieval"
)

func requiredStages(c store.CellKey) []string {
	if c.Arm == store.ArmRaw {
		return []string{StageIndex, StageRetrieval}
	}
	return []string{StageExtraction, StageIndex, StageRetrieval}
}

func addChecked(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

// validateStages refuses malformed accounting before any arithmetic.
func validateStages(stages []StageCost, cells map[store.CellKey]*CellRow) error {
	seen := map[string]bool{}
	for _, s := range stages {
		switch {
		case s.ID == "" || s.Stage == "" || len(s.Cells) == 0:
			return ident.Fail(ident.CodeUsage, "stage cost identity")
		case seen[s.ID]:
			return ident.Fail(ident.CodeDuplicateID, "stage cost")
		case !s.InputSHA.Valid():
			return ident.Fail(ident.CodeUsage, "stage cost binding")
		case s.KnownPico < 0 || (s.LatencyMS != nil && *s.LatencyMS < 0):
			return ident.Fail(ident.CodeUsage, "stage cost amount")
		}
		seen[s.ID] = true
		in := map[store.CellKey]bool{}
		for _, k := range s.Cells {
			if cells[k] == nil {
				return ident.Fail(ident.CodeUsage, "stage cost cell")
			}
			if in[k] { // a repeated cell would be charged twice
				return ident.Fail(ident.CodeDuplicateID, "stage cost cell")
			}
			in[k] = true
		}
	}
	return nil
}

// Compare builds the report from the read-only snapshot, the judge plan and the final judge's
// outcomes. Every planned task stays in the denominator (correct / all scheduled); failed,
// unparsed, unknown and unrun are never counted as a semantic no; raw appears once; outcomes of
// a different judge, stale answers, duplicates and unknown tasks are refused. jp may be nil for
// an answer-side report with no judge.
func Compare(p ComparisonPolicy, snap ExecutionSnapshot, jp judge.JudgePlan, outs []judge.Outcome, cov []CoverageRow) (Report, error) {
	return compare(p, snap, &jp, outs, cov)
}

// Execution is the answer-side report (no judge): the judge columns stay unrun.
func Execution(p ComparisonPolicy, snap ExecutionSnapshot) (Report, error) {
	return compare(p, snap, nil, nil, nil)
}

func compare(p ComparisonPolicy, snap ExecutionSnapshot, jp *judge.JudgePlan, outs []judge.Outcome, cov []CoverageRow) (Report, error) {
	ap := snap.Plan
	if err := ap.CheckSchedule(); err != nil {
		return Report{}, err
	}
	if p.Denominator != ap.Suite.Denominator {
		return Report{}, ident.Fail(ident.CodeDenominator, "policy denominator")
	}
	var jid ident.SHA256
	links := map[string]judge.PacketLink{}
	if jp != nil {
		jid = jp.Judge.ID()
		if jp.AnswerPlanID != ap.PlanID {
			return Report{}, drift("judge plan of another answer plan")
		}
		if jid != snap.ExpectedJudgeID || (snap.Calibration.FinalJudge != "" && snap.Calibration.FinalJudge != jid) {
			return Report{}, drift("final judge")
		}
		if snap.Calibration.SampleID != "" && snap.Calibration.SampleID != jp.O2.SampleID {
			return Report{}, drift("calibration of another O2 sample")
		}
		for _, l := range jp.Links {
			links[l.TaskID] = l
		}
	}
	exec := map[string]TaskExec{}
	for _, t := range snap.Tasks {
		if _, dup := exec[t.TaskID]; dup {
			return Report{}, ident.Fail(ident.CodeDuplicateID, "task")
		}
		exec[t.TaskID] = t
	}
	planned := map[string]answer.PlanTask{}
	for _, t := range ap.Tasks {
		if _, ok := exec[t.TaskID]; !ok {
			return Report{}, drift("task missing from the snapshot " + t.TaskID)
		}
		planned[t.TaskID] = t
	}
	byTask := map[string]judge.Outcome{}
	for _, o := range outs {
		l, ok := links[o.TaskID]
		switch {
		case o.JudgeID != jid:
			return Report{}, drift("outcome of another judge")
		case !ok:
			return Report{}, ident.Fail(ident.CodeUsage, "outcome of a task without a judge link")
		case o.AnswerSHA != l.AnswerSHA || exec[o.TaskID].Selected == nil || exec[o.TaskID].Selected.AnswerSHA != o.AnswerSHA:
			return Report{}, drift("stale answer in an outcome")
		}
		if _, dup := byTask[o.TaskID]; dup {
			return Report{}, ident.Fail(ident.CodeDuplicateID, "outcome")
		}
		byTask[o.TaskID] = o
	}
	covOf := map[string]CoverageRow{}
	for _, c := range cov {
		if _, ok := planned[c.TaskID]; !ok {
			return Report{}, ident.Fail(ident.CodeUsage, "coverage of a task outside the plan")
		}
		if _, dup := covOf[c.TaskID]; dup {
			return Report{}, ident.Fail(ident.CodeDuplicateID, "coverage")
		}
		covOf[c.TaskID] = c
	}

	cellIdx := map[store.CellKey]*CellRow{}
	var cells []*CellRow
	for _, t := range ap.Tasks {
		if cellIdx[t.Cell] == nil {
			r := &CellRow{Name: answer.CellName(t.Cell), Cell: t.Cell}
			cellIdx[t.Cell] = r
			cells = append(cells, r)
		}
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].Name < cells[j].Name })
	latKnown := map[store.CellKey]bool{}
	latSum := map[store.CellKey]int64{}
	for _, c := range cells {
		latKnown[c.Cell] = true
	}
	// judge verdict per (cell, question): yes/no only for an eligible task with such an outcome
	verdict := map[store.CellKey]map[string]string{}
	for _, t := range ap.Tasks {
		c := cellIdx[t.Cell]
		x := exec[t.TaskID]
		c.Scheduled++
		for _, a := range x.Attempts {
			if a.Status != "cancelled" {
				c.Attempted++
				break
			}
		}
		for _, a := range x.Attempts {
			if a.CostKnown {
				c.FullCostKnownPico += a.KnownPico
			} else {
				c.CostUnknown = true
				c.UnknownReservePic += a.UnknownReservePico
			}
			if a.LatencyMS == nil || *a.LatencyMS < 0 {
				latKnown[t.Cell] = false
			} else if v, ok := addChecked(latSum[t.Cell], *a.LatencyMS); ok {
				latSum[t.Cell] = v
			} else {
				return Report{}, ident.Fail(ident.CodeUsage, "latency overflow")
			}
		}
		switch x.State {
		case answer.StateAccepted:
			c.Valid++
			if x.Selected != nil && x.Selected.Output.Abstained {
				c.Abstentions++
			}
		case answer.StateFailed, answer.StateProtocolError:
			c.AnswerFailed++
		case answer.StateUnknown, answer.StateRunning:
			c.AnswerUnknown++
		case answer.StateUnrun:
			c.AnswerUnrun++
		case answer.StateRetrievalFailed:
			c.RetrievalFailed++
		case answer.StateBudgetBlocked:
			c.BudgetStopped++
		}
		if jp != nil && x.State == answer.StateAccepted {
			if _, linked := links[t.TaskID]; linked {
				c.Eligible++
				st := judge.StateUnrun
				if o, ok := byTask[t.TaskID]; ok {
					st = o.State
				}
				switch st {
				case judge.StateYes:
					c.JudgeYes++
				case judge.StateNo:
					c.JudgeNo++
				case judge.StateUnparsed:
					c.JudgeUnparsed++
				case judge.StateFailed:
					c.JudgeFailed++
				case judge.StateUnknown:
					c.JudgeUnknown++
				case judge.StateBudgetBlocked:
					c.JudgeBudget++
				default:
					c.JudgeUnrun++
				}
				if st == judge.StateYes || st == judge.StateNo {
					if verdict[t.Cell] == nil {
						verdict[t.Cell] = map[string]string{}
					}
					verdict[t.Cell][string(t.Question)] = string(st)
				}
			}
		}
		if cr, ok := covOf[t.TaskID]; ok {
			if cr.Applicable {
				c.Coverage.Applicable++
				c.Coverage.BytesCovered += cr.BytesCovered
				c.Coverage.BytesRequired += cr.BytesRequired
				if cr.CompleteGroup {
					c.Coverage.CompleteGroups++
				}
			} else {
				c.Coverage.NotApplicable++
			}
		}
	}
	if err := validateStages(snap.Stage, cellIdx); err != nil {
		return Report{}, err
	}
	have := map[store.CellKey]map[string]bool{}
	for _, s := range snap.Stage {
		for _, k := range s.Cells {
			c := cellIdx[k]
			sum, ok := addChecked(c.FullCostKnownPico, s.KnownPico)
			if !ok {
				return Report{}, ident.Fail(ident.CodeUsage, "stage cost overflow")
			}
			c.FullCostKnownPico = sum
			if have[k] == nil {
				have[k] = map[string]bool{}
			}
			have[k][s.Stage] = true
			c.CostUnknown = c.CostUnknown || s.Unknown
			if s.LatencyMS == nil {
				latKnown[k] = false
			} else if v, ok := addChecked(latSum[k], *s.LatencyMS); ok {
				latSum[k] = v
			} else {
				return Report{}, ident.Fail(ident.CodeUsage, "latency overflow")
			}
		}
	}
	for _, c := range cells {
		for _, st := range requiredStages(c.Cell) {
			if !have[c.Cell][st] {
				c.CostUnknown, latKnown[c.Cell] = true, false
			}
		}
	}
	for _, c := range cells {
		c.Correct, c.CorrectLow = c.JudgeYes, c.JudgeYes
		c.CorrectHigh = c.JudgeYes + c.JudgeUnparsed + c.JudgeFailed + c.JudgeUnknown + c.JudgeUnrun + c.JudgeBudget
		if j := c.JudgeYes + c.JudgeNo; j > 0 {
			v := float64(c.JudgeYes) / float64(j)
			c.CorrectOverJudged = &v
		}
		if latKnown[c.Cell] {
			v := latSum[c.Cell]
			c.LatencyMS = &v
		}
	}

	rep := Report{FinancialProtocol: rundb.FinancialProtocol, PolicyID: p.ID(), JudgeID: jid, PlanID: ap.PlanID, TotalTasks: len(ap.Tasks), Guardrails: append([]GuardrailDisposition{}, snap.Guardrails...),
		Scopes: append([]ScopeAccount{}, snap.Scopes...), Pairs: []PairRow{}}
	for _, c := range cells {
		rep.Cells = append(rep.Cells, *c)
	}
	qs := map[string]bool{}
	for _, t := range ap.Tasks {
		qs[string(t.Question)] = true
	}
	var qids []string
	for q := range qs {
		qids = append(qids, q)
	}
	sort.Strings(qids)
	for _, pr := range p.Pairs {
		if cellIdx[pr[0]] == nil || cellIdx[pr[1]] == nil {
			continue
		}
		row := PairRow{A: pr[0], B: pr[1]}
		for _, q := range qids {
			a, b := verdict[pr[0]][q], verdict[pr[1]][q]
			switch {
			case a == "" || b == "":
				row.Missing++
			case a == "yes" && b == "no":
				row.Wins++
			case a == "no" && b == "yes":
				row.Losses++
			default:
				row.Ties++
			}
		}
		rep.Pairs = append(rep.Pairs, row)
	}
	c := snap.Calibration
	rep.Calibration = CalibrationSummary{Status: c.Status, GatePassed: c.Gate.Passed, FinalJudge: c.FinalJudge, OwnerDecisive: c.OwnerDecisive, OwnerAgree: c.OwnerAgree}
	if rep.Calibration.Status == "" {
		rep.Calibration.Status = "none"
	}
	if jp != nil {
		rep.Selection = selectS1(p, snap, rep.Cells, jp.O2.SampleID)
	}
	return rep, nil
}

// selectS1 applies the S1 rule over the hybrid cells with a complete schedule.
func selectS1(p ComparisonPolicy, snap ExecutionSnapshot, cells []CellRow, sample ident.SHA256) Selection {
	sel := Selection{Calibrated: calibrated(snap, sample), ConditionalOn: []string{}}
	disp := map[string]string{}
	for _, g := range snap.Guardrails {
		disp[g.ID] = g.Status
	}
	ids := append([]string(nil), p.ConditionalOn...)
	for _, g := range snap.Guardrails {
		if !contains(ids, g.ID) {
			ids = append(ids, g.ID)
		}
	}
	for _, id := range ids {
		if s := disp[id]; s != "closed" && s != "accepted_risk" {
			sel.ConditionalOn = append(sel.ConditionalOn, id)
		}
	}
	var cand []CellRow
	for _, c := range cells {
		if c.Cell.Arm == store.ArmHybrid && c.Scheduled == p.Denominator {
			cand = append(cand, c)
		}
	}
	base, reason := "inconclusive", ReasonNoCandidates
	var winner *store.CellKey
	if len(cand) > 0 {
		top := 0
		for _, c := range cand {
			top = max(top, c.Correct)
		}
		var tied []CellRow
		for _, c := range cand {
			if c.Correct == top {
				tied = append(tied, c)
			}
		}
		base, reason, winner = resolveTie(tied)
	}
	sel.Base, sel.Reason, sel.Winner = base, reason, winner
	switch {
	case !sel.Calibrated:
		sel.Status = "Exploratory"
	case base == "chosen" && len(sel.ConditionalOn) > 0:
		sel.Status = "Conditional"
	default:
		sel.Status = map[string]string{"chosen": "Chosen", "tie": "Tie", "inconclusive": "Inconclusive"}[base]
	}
	return sel
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// resolveTie: one top cell wins; otherwise the lowest measured full cost, then the lowest
// latency. An unknown cost or latency can never decide: the result is inconclusive.
func resolveTie(tied []CellRow) (string, ident.Code, *store.CellKey) {
	win := func(c CellRow, r ident.Code) (string, ident.Code, *store.CellKey) {
		k := c.Cell
		return "chosen", r, &k
	}
	if len(tied) == 1 {
		return win(tied[0], ReasonCorrect)
	}
	for _, c := range tied {
		if c.CostUnknown {
			return "inconclusive", ReasonCostUnknown, nil
		}
	}
	low := tied[0].FullCostKnownPico
	for _, c := range tied {
		low = min(low, c.FullCostKnownPico)
	}
	var cheap []CellRow
	for _, c := range tied {
		if c.FullCostKnownPico == low {
			cheap = append(cheap, c)
		}
	}
	if len(cheap) == 1 {
		return win(cheap[0], ReasonTieBreakCost)
	}
	for _, c := range cheap {
		if c.LatencyMS == nil {
			return "inconclusive", ReasonLatencyUnknown, nil
		}
	}
	fast := *cheap[0].LatencyMS
	for _, c := range cheap {
		fast = min(fast, *c.LatencyMS)
	}
	var quick []CellRow
	for _, c := range cheap {
		if *c.LatencyMS == fast {
			quick = append(quick, c)
		}
	}
	if len(quick) == 1 {
		return win(quick[0], ReasonTieBreakLat)
	}
	return "tie", ReasonTie, nil
}
