package attempt_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/attempt"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/runner"
)

type journal struct {
	admitted  []rundb.AdmitIn
	finished  []rundb.FinishIn
	err       error
	finishErr error
}

func (j *journal) Admit(in rundb.AdmitIn) (rundb.Admission, error) {
	if j.err != nil {
		return rundb.Admission{}, j.err
	}
	j.admitted = append(j.admitted, in)
	n := len(j.admitted)
	return rundb.Admission{AttemptID: fmt.Sprintf("%s/a%d", in.TaskID, n), ClaimSeq: int64(n), N: n}, nil
}
func (j *journal) Finish(in rundb.FinishIn) (bool, error) {
	j.finished = append(j.finished, in)
	return true, j.finishErr
}

type backend struct {
	requests []runner.Request
	fn       func(context.Context, runner.Request) runner.Completion
}

func (*backend) Profile() runner.Profile {
	return runner.Profile{Kind: "fake", Model: "test", AdapterVersion: "test/1", MaxOutputTokens: 32, JSONSchemaMode: runner.SchemaModeNative}
}
func (b *backend) Generate(ctx context.Context, r runner.Request) runner.Completion {
	b.requests = append(b.requests, r)
	if b.fn != nil {
		return b.fn(ctx, r)
	}
	one := int64(1)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"ok":true}`), Usage: runner.Usage{ProviderRequests: &one, InputTokens: &one, OutputTokens: &one}}
}

func task(id string) attempt.Task {
	return attempt.Task{TaskID: id, RunnerFP: "verified-fp", ReservePico: 100, Request: runner.Request{TaskID: id, AttemptID: "plan", Input: "synthetic", Schema: []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`), Limits: runner.Limits{MaxInputBytes: 1000, MaxOutputBytes: 1000, MaxOutputTokens: 32}}}
}
func options() attempt.Options {
	return attempt.Options{Timeout: time.Second, Classify: func(_ rundb.Admission, r runner.Result, e error) rundb.FinishIn {
		if e != nil {
			panic(e)
		}
		return rundb.FinishIn{Status: string(rundb.StateAccepted), OutputJSON: string(r.Payload), OutputSHA: ident.HashBytes(r.Payload), CostKnown: true}
	}}
}

func TestDriverOwnsAttemptBindingUsageAndClock(t *testing.T) {
	j, b := &journal{}, &backend{}
	o := options()
	t0 := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	var events []string
	o.Now = func() time.Time { events = append(events, "now"); return t0 }
	o.AfterAdmit = func(a rundb.Admission) error { events = append(events, "admitted"); return nil }
	b.fn = func(ctx context.Context, r runner.Request) runner.Completion {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("no call timeout")
		}
		events = append(events, "called")
		one := int64(1)
		return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"ok":true}`), Usage: runner.Usage{ProviderRequests: &one}}
	}
	o.Classify = func(a rundb.Admission, r runner.Result, e error) rundb.FinishIn {
		events = append(events, "classified")
		if e != nil || r.Status != runner.StatusOK {
			t.Fatalf("runner: %+v %v", r, e)
		}
		return rundb.FinishIn{AttemptID: "wrong", ClaimSeq: 999, Status: "accepted", Now: t0.Add(time.Hour), Usage: runner.Usage{AdapterAttempts: 999}, CostKnown: true}
	}
	o.AfterFinish = func(a rundb.Admission, in rundb.FinishIn) error { events = append(events, "finished"); return nil }
	if err := attempt.RunTask(context.Background(), j, b, task("one"), o); err != nil {
		t.Fatal(err)
	}
	if len(j.finished) != 1 {
		t.Fatal(j.finished)
	}
	in := j.finished[0]
	if in.AttemptID != "one/a1" || in.ClaimSeq != 1 || !in.Now.Equal(t0) || in.Usage.ProviderRequests == nil || *in.Usage.ProviderRequests != 1 || in.Usage.AdapterAttempts == 999 {
		t.Fatalf("callback replaced owned fields: %+v", in)
	}
	if b.requests[0].AttemptID != "one/a1" || b.requests[0].Input != "synthetic" {
		t.Fatal("request changed")
	}
	if !reflect.DeepEqual(events, []string{"now", "admitted", "called", "now", "classified", "finished"}) {
		t.Fatal(events)
	}
}

func TestRetryPolicyAndFinalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		permit       bool
		want         int
	}{
		{"answer protocol", "protocol_error", true, 2}, {"judge protocol", "protocol_error", false, 1},
		{"transport", "failed", true, 2}, {"unknown", "unknown", true, 1}, {"accepted", "accepted", true, 1}, {"cancelled", rundb.StatusCancelled, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, b := &journal{}, &backend{}
			o := options()
			calls := 0
			waits := 0
			o.Classify = func(_ rundb.Admission, _ runner.Result, _ error) rundb.FinishIn {
				calls++
				if calls == 1 {
					return rundb.FinishIn{Status: tc.status, ErrorCode: "transport"}
				}
				return rundb.FinishIn{Status: "accepted"}
			}
			o.Retry = func(a rundb.Admission, in rundb.FinishIn) bool { return tc.permit && a.N < 2 }
			o.Backoff = func(n int) time.Duration { return time.Duration(n) * time.Second }
			o.Sleep = func(d time.Duration) {
				waits++
				if d != time.Second {
					t.Error(d)
				}
			}
			if err := attempt.RunTask(context.Background(), j, b, task("t"), o); err != nil {
				t.Fatal(err)
			}
			if len(b.requests) != tc.want || waits != tc.want-1 {
				t.Fatalf("calls=%d waits=%d", len(b.requests), waits)
			}
			if tc.want == 2 {
				a, z := b.requests[0], b.requests[1]
				a.AttemptID = ""
				z.AttemptID = ""
				if !reflect.DeepEqual(a, z) {
					t.Fatal("retry changed logical request")
				}
			}
		})
	}
}

func TestAdmissionRefusalAndFaultBoundaries(t *testing.T) {
	crash := errors.New("crash")
	for _, tc := range []struct {
		name                     string
		admit, finish, errorWant error
		afterAdmit, afterFinish  bool
		calls, finishes          int
	}{
		{name: "not dispatchable", admit: rundb.ErrNotDispatchable},
		{name: "budget", admit: ident.Fail(ident.CodeBudget, "cap")},
		{name: "store error", admit: crash, errorWant: crash},
		{name: "crash after admit", afterAdmit: true, errorWant: crash},
		{name: "finish error", finish: crash, errorWant: crash, calls: 1, finishes: 1},
		{name: "crash after finish", afterFinish: true, errorWant: crash, calls: 1, finishes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, b := &journal{err: tc.admit, finishErr: tc.finish}, &backend{}
			o := options()
			if tc.afterAdmit {
				o.AfterAdmit = func(rundb.Admission) error { return crash }
			}
			if tc.afterFinish {
				o.AfterFinish = func(rundb.Admission, rundb.FinishIn) error { return crash }
			}
			err := attempt.RunTask(context.Background(), j, b, task("t"), o)
			if !errors.Is(err, tc.errorWant) || len(b.requests) != tc.calls || len(j.finished) != tc.finishes {
				t.Fatalf("err=%v calls=%d finishes=%d", err, len(b.requests), len(j.finished))
			}
		})
	}
}

func TestCancelAndSharedStopPreventAdmission(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		j, b := &journal{}, &backend{}
		o := options()
		if cancelled {
			cancel()
		} else {
			o.Stopped = func() bool { return true }
		}
		if err := attempt.RunTask(ctx, j, b, task("t"), o); err != nil {
			t.Fatal(err)
		}
		cancel()
		if len(j.admitted) != 0 || len(b.requests) != 0 {
			t.Fatal("stopped task dispatched")
		}
	}
}

func TestTasksCanBeRegisteredImmediatelyBeforeExecution(t *testing.T) {
	d, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, err = d.EnsureRun(rundb.RunSpec{Scope: "dynamic", Kind: "answer", PlanSHA: ident.HashBytes([]byte("p")), Billing: rundb.BillingLocal, CallsCap: 7, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	b := &backend{}
	for i := 0; i < 3; i++ {
		task := task(fmt.Sprintf("step-%d", i))
		fp, err := runner.Fingerprint(task.Request, b.Profile())
		if err != nil {
			t.Fatal(err)
		}
		task.RunnerFP = fp
		if err := d.AddTasks([]rundb.TaskSpec{{TaskID: task.TaskID, Scope: "dynamic", Kind: "answer", RequestSHA: ident.SHA256(fp), State: rundb.StateUnrun}}); err != nil {
			t.Fatal(err)
		}
		if err := attempt.RunTask(context.Background(), d, b, task, options()); err != nil {
			t.Fatal(err)
		}
	}
	if calls, err := d.Calls("dynamic"); err != nil || calls != 3 {
		t.Fatalf("calls %d %v", calls, err)
	}
}
