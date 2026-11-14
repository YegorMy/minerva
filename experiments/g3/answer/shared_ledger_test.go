package answer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/report"
)

func TestSolM085CalEvalAnswerSharedLedger(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "aggregate.jsonl")
	makePlan := func(split, scope string) *fx {
		f := newFx(t, fxOpts{full: true, nq: 1, ledger: ledger})
		f.in.Suite.Split = split
		f.in.Budget.Scope = scope
		f.in.Budget.TotalCapPico = 2 * answer.DefaultStageCapPico
		return f
	}
	cal := makePlan("cal", answer.DefaultBudgetScope)
	eval := makePlan("eval", answer.EvalBudgetScope)
	cp, ep := cal.seal(t), eval.seal(t)
	if cp.PlanID == ep.PlanID || cp.Budget.Scope == ep.Budget.Scope {
		t.Fatal("cal/eval bindings collide")
	}
	third := makePlan("eval", "g3-sol-over-budget")
	if _, err := answer.Seal(context.Background(), third.dir, third.in); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("combined reservations did not exhaust aggregate cap: %v", err)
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
	settled, err := report.Settle(eval.dir, ledger, eval.in.Now(), func() ([]byte, error) { return []byte(`{"scope":"eval"}`), nil })
	if err != nil || len(settled) != 1 {
		t.Fatalf("settle: %+v %v", settled, err)
	}
	cs, ce := answer.Status(cal.dir)
	es, ee := answer.Status(eval.dir)
	if ce != nil || ee != nil || cs.AllocationState != rundb.AllocOpen || es.AllocationState != rundb.AllocClosed {
		t.Fatalf("cal %+v (%v), eval %+v (%v)", cs, ce, es, ee)
	}
	b, err := os.ReadFile(ledger)
	if err != nil || strings.Count(string(b), `"kind":"allocation"`) != 2 || strings.Count(string(b), `"kind":"settlement"`) != 1 {
		t.Fatalf("ledger: %s %v", b, err)
	}
}
