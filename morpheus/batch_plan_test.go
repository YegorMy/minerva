package morpheus

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

type slowObserve struct {
	DriverStore
	d time.Duration
}

func (s slowObserve) ReadObservation(ctx context.Context, a model.Auth, space, conv string) (model.Observation, error) {
	time.Sleep(s.d) // a long source read, longer than the lease TTL
	return s.DriverStore.ReadObservation(ctx, a, space, conv)
}

func planRig(t *testing.T) (*env, *openaicompat.BatchClient) {
	t.Helper()
	e := newEnv(t, true, time.Now().UTC())
	client, err := openaicompat.NewBatch(openaicompat.Config{BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", SchemaMode: runner.SchemaModeNative, MaxOutputTokens: 4096})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerProfile, e.cfg.RunnerProfileID = client.Profile(), model.RunnerProfileDigest(client.Profile())
	e.job = e.newJob("plan-ledger", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(1_000_000_000), MaxCallsPerWork: 1})
	return e, client
}

func TestPlanStopsOnLostLeaseBusyOrInterrupt(t *testing.T) {
	for _, c := range []struct {
		sum  JobSummary
		want error
		r    model.ReasonCode
	}{
		{JobSummary{LeaseLost: true}, model.ErrConflict, model.ReasonLeaseLost},
		{JobSummary{Busy: true}, model.ErrConflict, model.ReasonClaimHeld},
		{JobSummary{Interrupt: true}, context.Canceled, ""},
	} {
		err := c.sum.Stop()
		if !errors.Is(err, c.want) || model.ReasonOf(err) != c.r {
			t.Fatalf("%+v -> %v", c.sum, err)
		}
	}
	if err := (JobSummary{}).Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestBatchPrepareEmptyPlanIsNotBudgetExhausted(t *testing.T) {
	e, client := planRig(t)
	x, err := New(pa, e.st, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "empty", Template: &e.tmpl, Apply: e.st})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.root, "batch")
	b, err := NewBatchRun(x, e.st, client, dir)
	if err != nil {
		t.Fatal(err)
	}
	// No Plan ran: the job has no tasks.
	_, err = b.Prepare(e.ctx, e.job.ID, BatchLimits{Requests: 4, FileBytes: 1 << 20, InputTokens: 1 << 20})
	if model.ReasonOf(err) != model.ReasonNoWork {
		t.Fatalf("empty plan: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("an empty prepare left a batch directory")
	}
}

// A source read longer than the lease TTL must not stop an offline plan: Plan takes no lease.
func TestBatchPlanSurvivesReadLongerThanLeaseTTL(t *testing.T) {
	e, client := planRig(t)
	slow := slowObserve{DriverStore: e.st, d: 400 * time.Millisecond}
	x, err := New(pa, slow, BackendGenerator(client), batchTestPrice{}, nil, Config{Owner: "slow", Template: &e.tmpl, Apply: e.st, LeaseTTL: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(x, slow, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Plan(e.ctx)
	if err != nil || sum.Stop() != nil || sum.Windows < 4 {
		t.Fatalf("plan %+v %v", sum, err)
	}
	if n := e.count("SELECT lease_term FROM extraction_jobs WHERE id=?", e.job.ID); n != 0 {
		t.Fatalf("plan took a processing lease (term %d)", n)
	}
}
