package answer_test

import (
	"context"
	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/suite"

	"testing"
)

type deltaGold struct{}

func (deltaGold) Gold(id question.OpaqueID) (suite.Gold, bool) {
	return suite.Gold{ID: id, Answerability: "answerable", Required: []string{"synthetic fact"}}, true
}
func (deltaGold) Category(question.OpaqueID) (string, bool) { return "user_fact", true }
func (deltaGold) SupportText(question.OpaqueID) ([]string, error) {
	return []string{"synthetic support"}, nil
}
func TestSmokeCannotProduceCalJudgePlan(t *testing.T) {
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
