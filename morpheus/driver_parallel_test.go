package morpheus

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/storage"
)

type orderedApply struct {
	storage.ApplyStore
	order []string
}

func (s *orderedApply) RecordApplyIntent(ctx context.Context, a model.Auth, in model.ApplyIntent) (model.ApplyRecord, error) {
	s.order = append(s.order, in.Plan.Outputs[0].WorkKey)
	return s.ApplyStore.RecordApplyIntent(ctx, a, in)
}

func parallelDriver(t *testing.T, e *env, st DriverStore, job model.JobRecord, ex *Executor, k int, retry bool) *Driver {
	t.Helper()
	d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: job.ID, Concurrency: k, RetryUnknownTransportOnce: retry})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParallelGenerationBoundsCallsAndAppliesInPlanOrder(t *testing.T) {
	e := newEnv(t, true)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	var want []string
	release := map[string]chan struct{}{}
	for i := range e.cr.Windows {
		we := e.work(i)
		want = append(want, we.WorkKey)
		release[we.WorkKey] = make(chan struct{})
	}
	entered := make(chan string, len(want))
	finished := make(chan string, len(want))
	var active, peak atomic.Int64
	e.gen.onRun = func(ctx context.Context, req runner.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		entered <- req.TaskID
		select {
		case <-release[req.TaskID]:
		case <-ctx.Done():
		}
		finished <- req.TaskID
	}
	ap := &orderedApply{ApplyStore: e.st}
	ex := e.exec(e.st, "parallel", true, func(c *Config) { c.Apply = ap })
	d := parallelDriver(t, e, e.st, e.job, ex, 2, false)
	done := make(chan error, 1)
	go func() {
		sum, err := d.Run(ctx)
		if err == nil && (sum.Applied != len(want) || sum.Dispatch != len(want)) {
			err = errors.New("wrong parallel summary")
		}
		done <- err
	}()
	for start := 0; start < len(want); start += 2 {
		got := map[string]bool{}
		for i := 0; i < min(2, len(want)-start); i++ {
			select {
			case id := <-entered:
				got[id] = true
			case <-ctx.Done():
				t.Fatal("generators did not overlap")
			}
		}
		for i := min(start+2, len(want)) - 1; i >= start; i-- {
			if !got[want[i]] {
				t.Fatalf("wrong group: %v", got)
			}
			close(release[want[i]])
			select {
			case id := <-finished:
				if id != want[i] {
					t.Fatal("completion not reversed")
				}
			case <-ctx.Done():
				t.Fatal("generator did not finish")
			}
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 2 || active.Load() != 0 || !reflect.DeepEqual(ap.order, want) {
		t.Fatalf("peak=%d active=%d apply=%v want=%v", peak.Load(), active.Load(), ap.order, want)
	}
	if e.totals(e.job).MeteredPicoUSD != int64(len(want))*e.ps.cost || e.totals(e.job).OpenReservedPico != 0 {
		t.Fatal("parallel accounting differs")
	}
}

type budgetProbeStore struct {
	DriverStore
	blocked atomic.Int64
	notify  chan struct{}
	once    sync.Once
	want    int64
}

func (s *budgetProbeStore) AdmitAndClaimFenced(ctx context.Context, a model.Auth, f model.ProcessingFence, r model.AdmitRequest) (model.Claim, error) {
	out, err := s.DriverStore.AdmitAndClaimFenced(ctx, a, f, r)
	if model.ReasonOf(err) == model.ReasonBudgetExhausted && s.blocked.Add(1) >= s.want {
		s.once.Do(func() { close(s.notify) })
	}
	return out, err
}

func TestParallelBudgetPressureWaitsForSettlementAndStopsAtTrueCap(t *testing.T) {
	for _, cost := range []int64{1, 777} {
		t.Run(map[int64]string{1: "temporary pressure", 777: "true cap"}[cost], func(t *testing.T) {
			e := newEnv(t, true)
			e.ps.cost = cost
			cap := int64(1005)
			if cost == 777 {
				cap = 1000
			}
			job := e.newJob("bounded-budget", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(cap), MaxCallsPerWork: 1})
			k := len(e.cr.Windows)
			if cost == 777 {
				k = 2
			}
			st := &budgetProbeStore{DriverStore: e.st, notify: make(chan struct{}), want: int64(k - 1)}
			ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
			defer cancel()
			e.gen.onRun = func(ctx context.Context, _ runner.Request) {
				select {
				case <-st.notify:
				case <-ctx.Done():
				}
			}
			ex := e.exec(st, "budget", true, func(c *Config) { c.Apply = e.st })
			sum, err := parallelDriver(t, e, st, job, ex, k, false).Run(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := len(e.cr.Windows)
			if cost == 777 {
				want = 1
			}
			if e.gen.count() != want || sum.Applied != want || sum.Dispatch != k || sum.Windows != len(e.cr.Windows) {
				t.Fatalf("sum=%+v calls=%d", sum, e.gen.count())
			}
			totals := e.totals(job)
			if totals.MeteredPicoUSD != int64(want)*cost || totals.OpenReservedPico != 0 || totals.UnknownReservedPico != 0 || totals.MeteredPicoUSD > cap {
				t.Fatalf("totals=%+v", totals)
			}
			if cost == 1 && (sum.Refusals[model.ReasonBudgetExhausted] != 0 || len(retryReport(t, e, job).Holes) != 0) {
				t.Fatal("temporary reserve pressure became a hole")
			}
			if cost == 777 && sum.Refusals[model.ReasonBudgetExhausted] != k-1 {
				t.Fatal("true cap not reported")
			}
		})
	}
}

// Unknown usage stays reserved; successful usage settles without mutating shared price state.
type usagePrice struct{ *fakePrice }

func (p usagePrice) Cost(profile runner.Profile, u runner.Usage) (int64, bool) {
	if u.InputTokens == nil {
		return 0, false
	}
	return p.fakePrice.Cost(profile, u)
}

func TestParallelCancellationJoinsAndRestartDoesNotResendUnknowns(t *testing.T) {
	e := newEnv(t, true)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	entered := make(chan struct{}, 2)
	var active atomic.Int64
	e.gen.onRun = func(ctx context.Context, _ runner.Request) {
		active.Add(1)
		defer active.Add(-1)
		entered <- struct{}{}
		<-ctx.Done()
	}
	e.gen.build = func(runner.Request) runner.Result {
		return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeUnknownOutcome}
	}
	ex := e.exec(e.st, "cancel", true, func(c *Config) { c.Apply = e.st })
	ex.ps = usagePrice{e.ps}
	done := make(chan error, 1)
	go func() { _, err := parallelDriver(t, e, e.st, e.job, ex, 2, false).Run(ctx); done <- err }()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("call not entered")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not join")
	}
	if active.Load() != 0 || e.gen.count() != 2 {
		t.Fatal("calls still running after return")
	}
	totals := e.totals(e.job)
	if totals.UnknownReservedPico != 2*e.ps.reserve || totals.OpenReservedPico != 0 {
		t.Fatalf("cancel lost reserves %+v", totals)
	}
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := blobfs.New(filepath.Join(e.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e.st, err = sqlite.Open(e.ctx, e.root, b)
	if err != nil {
		t.Fatal(err)
	}
	e.gen.onRun = nil
	e.gen.build = nil
	ex = e.exec(e.st, "restart", true, func(c *Config) { c.Apply = e.st })
	ex.ps = usagePrice{e.ps}
	d := parallelDriver(t, e, e.st, e.job, ex, 2, false)
	if _, err = d.Resume(e.ctx); err != nil || e.gen.count() != 2 || e.totals(e.job) != totals {
		t.Fatalf("resume resent unknowns: %v", err)
	}
	if _, err = d.Run(e.ctx); err != nil || e.gen.count() != len(e.cr.Windows) {
		t.Fatalf("run failed to finish unstarted: %v calls=%d", err, e.gen.count())
	}
	if got := e.totals(e.job); got.UnknownReservedPico != totals.UnknownReservedPico || got.OpenReservedPico != 0 || got.MeteredPicoUSD != int64(len(e.cr.Windows)-2)*e.ps.cost {
		t.Fatalf("restart totals %+v", got)
	}
}

func TestParallelTransportRetryOnceKeepsReserveAndReplays(t *testing.T) {
	e := newEnv(t, true)
	job := retryJob(e, 10000)
	first := e.work(0, job)
	e.gen.build = func(req runner.Request) runner.Result {
		if req.TaskID == first.WorkKey && req.AttemptID == attemptID(first) {
			return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeTransport}
		}
		return resultOf(req, runner.StatusOK, outputFor(req, "good"))
	}
	ex := e.exec(e.st, "retry-parallel", true, func(c *Config) { c.Apply = e.st })
	ex.ps = usagePrice{e.ps}
	d := parallelDriver(t, e, e.st, job, ex, 2, true)
	sum, err := d.Run(e.ctx)
	if err != nil || sum.Applied != len(e.cr.Windows) || e.gen.count() != len(e.cr.Windows)+1 {
		t.Fatalf("retry sum=%+v calls=%d err=%v", sum, e.gen.count(), err)
	}
	totals := e.totals(job)
	if totals.UnknownReservedPico != e.ps.reserve || totals.OpenReservedPico != 0 || totals.MeteredPicoUSD != int64(len(e.cr.Windows))*e.ps.cost || retryReport(t, e, job).Counts.TransportRetries != 1 {
		t.Fatalf("retry totals %+v", totals)
	}
	for _, resume := range []bool{true, false} {
		if resume {
			_, err = d.Resume(e.ctx)
		} else {
			_, err = d.Run(e.ctx)
		}
		if err != nil || e.gen.count() != len(e.cr.Windows)+1 || e.totals(job) != totals {
			t.Fatalf("replay charged again %v", err)
		}
	}
}
