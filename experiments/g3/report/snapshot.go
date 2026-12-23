package report

import (
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// StageInputs are the facts the run.db does not hold: shared stage costs, guardrail
// dispositions and the calibration of the final judge.
type StageInputs struct {
	Stage           []StageCost
	Guardrails      []GuardrailDisposition
	Calibration     judge.Calibration
	ExpectedJudgeID ident.SHA256
}

func scopeAccount(d *rundb.DB, scope string) (ScopeAccount, error) {
	run, err := d.Run(scope)
	if err != nil {
		return ScopeAccount{}, err
	}
	calls, err := d.Calls(scope)
	if err != nil {
		return ScopeAccount{}, err
	}
	ex, err := d.Exposure(scope)
	if err != nil {
		return ScopeAccount{}, err
	}
	sa := ScopeAccount{Scope: scope, Calls: calls, CallsCap: run.CallsCap, Billing: run.Billing}
	if run.Billing == rundb.BillingMetered {
		cap := run.StageCapPico
		sa.StageCapPico = &cap
		sa.SettledPico, sa.UnknownReservePico, sa.OpenReservePico = &ex.SettledPico, &ex.UnknownReservePico, &ex.OpenReservePico
	}

	return sa, nil
}

// LoadSnapshot reads the sealed answer plan and the run.db read-only: every planned task with
// its final state and all of its attempts. No model, key or network is touched.
func LoadSnapshot(runDir string, extra StageInputs) (ExecutionSnapshot, error) {
	plan, err := answer.LoadPlan(runDir)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	sel, err := answer.Selected(runDir)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	defer d.Close()
	scope := plan.Budget.Scope
	rows, err := d.Tasks(scope)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	have := map[string]rundb.TaskRow{}
	for _, r := range rows {
		have[r.TaskID] = r
	}
	costs, err := d.AttemptCosts(scope)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	snap := ExecutionSnapshot{Plan: plan, Stage: extra.Stage, Guardrails: extra.Guardrails, Calibration: extra.Calibration, ExpectedJudgeID: extra.ExpectedJudgeID}
	for _, t := range plan.Tasks {
		r, ok := have[t.TaskID]
		if !ok {
			return ExecutionSnapshot{}, ident.Fail(ident.CodeIdentityDrift, "task missing from run.db "+t.TaskID)
		}
		x := TaskExec{TaskID: t.TaskID, Cell: t.Cell, State: r.State}
		if s, ok := sel[t.TaskID]; ok {
			s := s
			x.Selected = &s
		}
		atts, err := d.Attempts(t.TaskID)
		if err != nil {
			return ExecutionSnapshot{}, err
		}
		for _, a := range atts {
			ac := AttemptAccount{ID: a.ID, N: a.N, Status: a.Status, ErrorCode: a.ErrorCode}
			if c, ok := costs[a.ID]; ok && c.Known {
				ac.CostKnown, ac.KnownPico = true, c.CostPico
			} else if ok && c.UnknownHeld {
				ac.UnknownReservePico = c.ReservePico
			} else if a.Status == rundb.StatusCancelled {
				ac.CostKnown = true // never dispatched
			} else {
				ac.UnknownReservePico = a.ReservePico
			}
			if !a.Started.IsZero() && !a.Finished.IsZero() {
				ms := a.Finished.Sub(a.Started) / time.Millisecond
				v := int64(ms)
				ac.LatencyMS = &v
			}
			x.Attempts = append(x.Attempts, ac)
		}
		snap.Tasks = append(snap.Tasks, x)
	}
	sc, err := scopeAccount(d, scope)
	if err != nil {
		return ExecutionSnapshot{}, err
	}
	snap.Scopes = append(snap.Scopes, sc)
	for _, js := range []string{judge.BudgetScope, judge.EvalScope, judge.ReferenceScope, judge.SyntheticScope} {
		if _, err := d.Run(js); err == nil {
			jc, err := scopeAccount(d, js)
			if err != nil {
				return ExecutionSnapshot{}, err
			}
			snap.Scopes = append(snap.Scopes, jc)
		}
	}
	return snap, nil
}
