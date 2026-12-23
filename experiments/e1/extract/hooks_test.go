package extract

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/runner"
)

func wrapOpts(e *env, be runner.Backend) Options {
	o := e.opts(be)
	o.InputWrap = func(w []byte) []byte { return append([]byte("<frame>\n"), w...) }
	o.WrapperID = "test-wrap/1"
	return o
}

func TestHooksOffIsFrozenBehaviour(t *testing.T) {
	e1, e2 := setup(t, nil), setup(t, nil)
	var seen []string
	be := &fakeBackend{fn: func(n int, in string) runner.Completion { seen = append(seen, in); return smart(n, in) }}
	r1, err := Run(context.Background(), func() Options { o := e1.opts(be); o.Concurrency = 1; return o }())
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range seen {
		if strings.HasPrefix(in, "<frame>") {
			t.Fatal("unwrapped input changed")
		}
	}
	r2, err := Run(context.Background(), wrapOpts(e2, &fakeBackend{fn: smart}))
	if err != nil {
		t.Fatal(err)
	}
	if r1.RunID == r2.RunID {
		t.Fatal("wrapper must change the run identity")
	}
}

func TestWrapInputGateAndStageCap(t *testing.T) {
	e := setup(t, nil)
	var wrapped atomic.Int64
	be := &fakeBackend{fn: func(n int, in string) runner.Completion {
		if strings.HasPrefix(in, "<frame>\n") {
			wrapped.Add(1)
		}
		return smart(n, in)
	}}
	var active, peak, entered atomic.Int64
	o := wrapOpts(e, be)
	o.Gate = func(context.Context) (func(), error) {
		entered.Add(1)
		n := active.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		return func() { active.Add(-1) }, nil
	}
	if rep, err := Run(context.Background(), o); err != nil || rep.OK != 2 || wrapped.Load() != 2 || entered.Load() != 2 || active.Load() != 0 {
		t.Fatalf("%+v %v wrapped=%d", rep, err, wrapped.Load())
	}
	// wrapper without id, and explicit run id with a wrapper, are refused
	bad := wrapOpts(e, be)
	bad.WrapperID = ""
	if _, err := Run(context.Background(), bad); err == nil {
		t.Error("InputWrap without WrapperID accepted")
	}
	bad = wrapOpts(e, be)
	bad.RunID = "x"
	if _, err := Run(context.Background(), bad); err == nil {
		t.Error("explicit RunID with wrapper accepted")
	}
	// stage cap blocks dispatch before any call
	e3 := setup(t, nil)
	be3 := &fakeBackend{fn: smart}
	o3 := wrapOpts(e3, be3)
	o3.StageCap = 1 // far below any worst case
	rep, err := Run(context.Background(), o3)
	if !errors.Is(err, artifact.ErrCeiling) || be3.Calls() != 0 || !rep.BudgetBlocked {
		t.Fatalf("%+v %v", rep, err)
	}
}
