package answer_test

import (
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/suite"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSolDeltaLockErrorRefusesDispatch(t *testing.T) {
	for _, tc := range []string{"missing ledger parent", "lock is directory"} {
		t.Run(tc, func(t *testing.T) {
			f := newFx(t, fxOpts{full: true, nq: 1})
			f.seal(t)
			o := f.opts()
			if tc == "missing ledger parent" {
				o.LedgerPath = filepath.Join(t.TempDir(), "absent", "ledger.jsonl")
			} else {
				if err := os.Remove(o.LedgerPath + ".lock"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(o.LedgerPath+".lock", 0700); err != nil {
					t.Fatal(err)
				}
			}
			b := newFake(f.profile)
			rep, err := answer.Run(context.Background(), f.dir, b, o)
			if err == nil || b.callCount() != 0 {
				t.Errorf("unverified allocation dispatched: err=%v calls=%d accepted=%d", err, b.callCount(), rep.Accepted)
			}
		})
	}
}

type deltaGold struct{}

func (deltaGold) Gold(id question.OpaqueID) (suite.Gold, bool) {
	return suite.Gold{ID: id, Answerability: "answerable", Required: []string{"synthetic fact"}}, true
}
func (deltaGold) Category(question.OpaqueID) (string, bool) { return "user_fact", true }
func (deltaGold) SupportText(question.OpaqueID) ([]string, error) {
	return []string{"synthetic support"}, nil
}
func TestSolDeltaSmokeCannotProduceCalJudgePlan(t *testing.T) {
	f := newFx(t, fxOpts{})
	p := f.seal(t)
	if p.CheckSchedule() == nil {
		t.Fatal("setup: expected a partial schedule")
	}
	b := newFake(f.profile)
	if _, err := answer.Run(context.Background(), f.dir, b, f.opts()); err != nil {
		t.Fatal(err)
	}
	sel, err := answer.Selected(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	jp, packets, err := judge.BuildPlan(deltaGold{}, f.qs, sel, p, judge.DefaultIdentity([]byte(`{"synthetic":"haiku"}`)), judge.HMACKey("0123456789abcdef0123456789abcdef"))
	if err == nil {
		t.Errorf("smoke accepted into judge scope=%s with %d packets", jp.BudgetScope, len(packets))
	}
}
