package judge_test

import (
	"aluna/minerva/experiments/g3/judge"
	"context"
	"testing"
)

func TestSolOldJudgeIdentityCannotExecuteCurrentImplementation(t *testing.T) {
	w := newWorld(t, 1)
	w.id.PromptSetSHA = h("previous prompt bytes")
	w.id.ParserSHA = h("previous parser")
	b := newFakeJudge()
	o := opts(t)
	p, ps := w.build(t)
	dir := t.TempDir()
	if err := judge.Register(dir, b, p, ps, w.sel, o); err != nil {
		return
	}
	_, err := judge.Run(context.Background(), dir, b, p, ps, w.sel, o)
	if b.callCount() != 0 {
		t.Fatalf("current implementation called %d times under old prompt/parser identity; err=%v", b.callCount(), err)
	}
}
