package answer_test

import (
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/answer"

	"testing"
)

func TestDenominatorMustMatchQuestions(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.in.Suite.Denominator++
	p, _, err := answer.Prepare(f.dir, f.in)
	if ident.CodeOf(err) != ident.CodeDenominator {
		t.Errorf("declared denominator %d but %d questions: planned %d tasks err=%v", f.in.Suite.Denominator, len(f.qs), len(p.Tasks), err)
	}
}
