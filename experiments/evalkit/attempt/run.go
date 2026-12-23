// Package attempt executes one prepared task through durable admission and technical
// retries. Benchmark adapters own preflight, classification and retry policy; this
// package does not schedule model/tool steps, own leases, or enumerate planned tasks.
package attempt

import (
	"context"
	"errors"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/runner"
)

// Journal atomically admits and finishes attempts. A task may have been registered
// immediately before RunTask; the driver never snapshots or caches a task list.
type Journal interface {
	Admit(rundb.AdmitIn) (rundb.Admission, error)
	Finish(rundb.FinishIn) (bool, error)
}

// Task is a prepared request. The caller must verify RunnerFP against the actual
// Request/backend profile AND the registered task's RequestSHA before execution.
// Legacy rundb.Admit records RunnerFP; it does not perform that comparison itself.
type Task struct {
	TaskID, RunnerFP string
	ReservePico      int64
	Request          runner.Request
}

// Options supplies the existing adapter policy and fault seams. Classify and Timeout
// are required. Classify must not mutate the Result it receives; only its status,
// error, output and cost fields are used. The driver owns admission binding, Usage
// and Now. Retry is additionally restricted to failed/protocol_error outcomes.
type Options struct {
	Timeout     time.Duration
	Now         func() time.Time
	Sleep       func(time.Duration)
	Stopped     func() bool
	Classify    func(rundb.Admission, runner.Result, error) rundb.FinishIn
	Retry       func(rundb.Admission, rundb.FinishIn) bool
	Backoff     func(attemptNumber int) time.Duration
	AfterAdmit  func(rundb.Admission) error
	AfterFinish func(rundb.Admission, rundb.FinishIn) error
}

// RunTask executes attempts until a final outcome, refusal, cancellation, shared stop
// or error. Admission refusal and cancellation end this task normally; the outer batch
// retains its existing context/report error precedence. Unknown is never retried.
// Preconditions: non-nil Journal, Backend and Classify, positive Timeout, and a
// nonempty TaskID equal to Request.TaskID. Violations return a configuration error
// before Admit; they are not recorded runtime task outcomes.
func RunTask(ctx context.Context, j Journal, b runner.Backend, task Task, o Options) error {
	if j == nil || b == nil || o.Classify == nil || o.Timeout <= 0 || task.TaskID == "" || task.Request.TaskID != task.TaskID {
		return errors.New("attempt: invalid execution configuration")
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	sleep := o.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for {
		if ctx.Err() != nil || (o.Stopped != nil && o.Stopped()) {
			return nil
		}
		adm, err := j.Admit(rundb.AdmitIn{TaskID: task.TaskID, RunnerFP: task.RunnerFP, ReservePico: task.ReservePico, Now: now()})
		switch {
		case errors.Is(err, rundb.ErrNotDispatchable), ident.CodeOf(err) == ident.CodeBudget:
			return nil
		case err != nil:
			return err
		}
		if o.AfterAdmit != nil {
			if err := o.AfterAdmit(adm); err != nil {
				return err
			}
		}
		req := task.Request
		req.AttemptID = adm.AttemptID
		callCtx, cancel := context.WithTimeout(ctx, o.Timeout)
		res, runErr := runner.Run(callCtx, b, req)
		cancel()
		finished := now()
		in := o.Classify(adm, res, runErr)
		in.AttemptID, in.ClaimSeq, in.Usage, in.Now = adm.AttemptID, adm.ClaimSeq, res.Usage, finished
		if _, err := j.Finish(in); err != nil {
			return err
		}
		if o.AfterFinish != nil {
			if err := o.AfterFinish(adm, in); err != nil {
				return err
			}
		}
		if (in.Status == string(rundb.StateFailed) || in.Status == string(rundb.StateProtocolError)) && o.Retry != nil && o.Retry(adm, in) {
			if o.Backoff != nil {
				if d := o.Backoff(adm.N); d > 0 {
					sleep(d)
				}
			}
			continue
		}
		return nil
	}
}
