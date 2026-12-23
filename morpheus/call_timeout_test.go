package morpheus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// D3: a hung provider call is bounded by Config.CallTimeout; the window becomes an unknown
// hole with its reserve held, there is no retry, and the Driver continues with the next window.
func TestCallTimeoutHungWindowIsUnknownHoleAndRunContinues(t *testing.T) {
	for _, name := range []string{"runner_classifies"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			var n atomic.Int32
			var hungDeadline atomic.Bool
			e.gen.onRun = func(ctx context.Context, req runner.Request) {
				if n.Add(1) == 1 {
					select { // hangs until the per-call deadline (the cap only keeps a red run finite)
					case <-ctx.Done():
						hungDeadline.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
					case <-time.After(30 * time.Second):
					}
				}
			}
			e.gen.build = func(req runner.Request) runner.Result {
				if req.TaskID == e.gen.req(0).TaskID {
					return runner.Result{TaskID: req.TaskID, AttemptID: req.AttemptID, Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1}}
				}
				return resultOf(req, runner.StatusOK, outputFor(req, "good"))
			}
			ex := e.exec(e.st, "d3", true, func(c *Config) { c.Apply = e.st; c.CallTimeout = 80 * time.Millisecond })
			d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
			if err != nil {
				t.Fatal(err)
			}
			sum, err := d.Run(e.ctx)
			totals := e.totals(e.job)
			we := model.WorkEpoch{WorkKey: model.WorkKey("a", pa.Principal, conv, e.cr.Windows[0].Key, e.cfg.ID()), Epoch: 1}
			o, oerr := e.st.LoadOutcome(e.ctx, pa, we)
			if !hungDeadline.Load() {
				t.Fatal("first call's ctx did not end with context.DeadlineExceeded")
			}
			if err != nil || oerr != nil || e.gen.count() != len(e.cr.Windows) || sum.Applied != len(e.cr.Windows)-1 ||
				o.Class != model.OutcomeUnknown || totals.UnknownReservedPico == 0 || totals.OpenReservedPico != 0 {
				t.Fatalf("hung call: err=%v calls=%d windows=%d sum=%+v outcome=%s totals=%+v", err, e.gen.count(), len(e.cr.Windows), sum, o.Class, totals)
			}
		})
	}
}

// D3: a Generator that really returns the context error at the per-call deadline (the shared
// fakeGen never does) still leaves an unknown window with its reserve, and the run continues.
type ctxErrorGenerator struct {
	base  *fakeGen
	calls int
}

func (g *ctxErrorGenerator) Profile() runner.Profile { return g.base.Profile() }
func (g *ctxErrorGenerator) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	g.calls++
	if g.calls == 1 {
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	}
	return resultOf(req, runner.StatusOK, outputFor(req, "good")), nil
}

func TestCallTimeoutGeneratorReturnsContextError(t *testing.T) {
	e := newEnv(t, true)
	g := &ctxErrorGenerator{base: e.gen}
	ex, err := New(pa, e.st, g, e.ps, nil, Config{Owner: "d3-ctxerr", Apply: e.st, Template: &e.tmpl, CallTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	sum, err := d.Run(ctx)
	we := model.WorkEpoch{WorkKey: model.WorkKey("a", pa.Principal, conv, e.cr.Windows[0].Key, e.cfg.ID()), Epoch: 1}
	o := e.outcome(we)
	if err != nil || errors.Is(ctx.Err(), context.DeadlineExceeded) || o.Class != model.OutcomeUnknown || sum.Applied != 3 || g.calls != 4 || len(e.attempts(we)) != 1 || e.totals(e.job).UnknownReservedPico != 1000 {
		t.Fatalf("actual ctx error: err=%v outcome=%s sum=%+v calls=%d totals=%+v", err, o.Class, sum, g.calls, e.totals(e.job))
	}
}
