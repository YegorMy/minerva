package answer_test

import (
	"context"

	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/report"
)

func TestCalEvalAnswerIndependentBudgets(t *testing.T) {
	makePlan := func(split, scope string) *fx {
		f := newFx(t, fxOpts{full: true, nq: 1})
		f.in.Suite.Split = split
		f.in.Budget.Scope = scope
		return f
	}
	cal := makePlan("cal", answer.DefaultBudgetScope)
	eval := makePlan("eval", answer.EvalBudgetScope)
	cp, ep := cal.seal(t), eval.seal(t)
	if cp.PlanID == ep.PlanID || cp.Budget.Scope == ep.Budget.Scope {
		t.Fatal("cal/eval bindings collide")
	}
	for _, f := range []*fx{cal, eval} {
		if rep, err := answer.Run(context.Background(), f.dir, newFake(f.profile), f.opts()); err != nil || rep.Accepted != 5 {
			t.Fatalf("run: %+v %v", rep, err)
		}
		snap, err := report.LoadSnapshot(f.dir, report.StageInputs{})
		if err != nil || len(snap.Scopes) != 1 || snap.Scopes[0].Scope != f.in.Budget.Scope || snap.Scopes[0].Calls != 5 {
			t.Fatalf("snapshot: %+v %v", snap.Scopes, err)
		}
	}
	cs, ce := answer.Status(cal.dir)
	es, ee := answer.Status(eval.dir)
	if ce != nil || ee != nil || cs.Calls != 5 || es.Calls != 5 || cs.Billing != rundb.BillingMetered || es.Billing != rundb.BillingMetered {
		t.Fatalf("cal %+v (%v), eval %+v (%v)", cs, ce, es, ee)
	}
}
