package morpheus

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// D3: a hung provider call is bounded by Config.CallTimeout; the window becomes an unknown
// hole with its reserve held, there is no retry, and the Driver continues with the next window.
func TestCallTimeoutHungWindowIsUnknownHoleAndRunContinues(t *testing.T) {
	for _, name := range []string{"runner_classifies", "generator_returns_ctx_error"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, true)
			var n atomic.Int32
			e.gen.onRun = func(ctx context.Context, req runner.Request) {
				if n.Add(1) == 1 {
					select { // hangs until the per-call deadline (the cap only keeps a red run finite)
					case <-ctx.Done():
					case <-time.After(3 * time.Second):
					}
				}
			}
			e.gen.build = func(req runner.Request) runner.Result {
				if req.TaskID == e.gen.req(0).TaskID {
					if name == "runner_classifies" {
						return runner.Result{TaskID: req.TaskID, AttemptID: req.AttemptID, Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome, Usage: runner.Usage{AdapterAttempts: 1}}
					}
					return runner.Result{}
				}
				return resultOf(req, runner.StatusOK, outputFor(req, "good"))
			}
			ex := e.exec(e.st, "d3", true, func(c *Config) { c.Apply = e.st; c.CallTimeout = 80 * time.Millisecond })
			d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			sum, err := d.Run(e.ctx)
			totals := e.totals(e.job)
			we := model.WorkEpoch{WorkKey: model.WorkKey("a", pa.Principal, conv, e.cr.Windows[0].Key, e.cfg.ID()), Epoch: 1}
			o, oerr := e.st.LoadOutcome(e.ctx, pa, we)
			if err != nil || oerr != nil || time.Since(start) > 2*time.Second || e.gen.count() != len(e.cr.Windows) || sum.Applied != len(e.cr.Windows)-1 ||
				o.Class != model.OutcomeUnknown || totals.UnknownReservedPico == 0 {
				t.Fatalf("hung call: err=%v calls=%d windows=%d sum=%+v outcome=%s totals=%+v", err, e.gen.count(), len(e.cr.Windows), sum, o.Class, totals)
			}
		})
	}
}
