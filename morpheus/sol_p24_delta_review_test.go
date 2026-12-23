package morpheus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/storage"
)

type solP24DeltaFinalize struct {
	DriverStore
	n    int
	lost bool
}

func (s *solP24DeltaFinalize) AcceptAttemptResult(ctx context.Context, a model.Auth, r model.AttemptResult, p []byte, f model.ClaimToken) (storage.AcceptOutcome, error) {
	s.n++
	if s.n == 1 && !s.lost {
		return storage.AcceptOutcome{}, errors.New("synthetic transient accept")
	}
	o, err := s.DriverStore.AcceptAttemptResult(ctx, a, r, p, f)
	if s.n == 1 && err == nil {
		return o, errors.New("synthetic lost accept reply")
	}
	return o, err
}

func (s *solP24DeltaFinalize) FinishAttempt(ctx context.Context, a model.Auth, r model.AttemptResult, f model.ClaimToken) error {
	s.n++
	if s.n == 1 && !s.lost {
		return errors.New("synthetic transient finish")
	}
	err := s.DriverStore.FinishAttempt(ctx, a, r, f)
	if s.n == 1 && err == nil {
		return errors.New("synthetic lost finish reply")
	}
	return err
}

func TestSolP24DeltaDriverFinalizeAfterCancel(t *testing.T) {
	for _, status := range []runner.Status{runner.StatusOK, runner.StatusCancelled} {
		for _, lost := range []bool{false, true} {
			t.Run(string(status)+map[bool]string{false: "_precommit", true: "_lost_reply"}[lost], func(t *testing.T) {
				e := newEnv(t, true)
				ctx, cancel := context.WithCancel(e.ctx)
				defer cancel()
				e.gen.onRun = func(context.Context, runner.Request) { cancel() }
				e.gen.always(status, "good")
				st := &solP24DeltaFinalize{DriverStore: e.st, lost: lost}
				ex := e.exec(st, "sol-delta", true, func(c *Config) { c.Apply = e.st })
				d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
				if err != nil {
					t.Fatal(err)
				}
				sum, err := d.Run(ctx)
				totals := e.totals(e.job)
				if !errors.Is(err, context.Canceled) || !sum.Interrupt || e.gen.count() != 1 || totals.MeteredPicoUSD != 777 || totals.OpenReservedPico != 0 || st.n != 2 {
					t.Fatalf("cancelled driver discarded measured result: sum=%+v err=%v calls=%d store_calls=%d totals=%+v", sum, err, e.gen.count(), st.n, totals)
				}
			})
		}
	}
}

func TestSolP24DeltaBusyDriverLeavesStoreUntouched(t *testing.T) {
	e := newEnv(t, false)
	if _, err := e.st.AcquireProcessingLease(e.ctx, pa, e.job.ID, "other-owner", time.Minute); err != nil {
		t.Fatal(err)
	}
	queries := []string{"SELECT COALESCE(SUM(seq),0) FROM extraction_observe_seq", "SELECT count(*) FROM extraction_progress", "SELECT count(*) FROM extraction_tasks", "SELECT count(*) FROM extraction_attempts", "SELECT count(*) FROM extraction_ledger", "SELECT lease_term FROM extraction_jobs"}
	before := make([]int, len(queries))
	for i, q := range queries {
		before[i] = e.count(q)
	}
	ex := e.exec(e.st, "sol-delta", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Run(e.ctx)
	if err != nil || !sum.Busy || e.gen.count() != 0 {
		t.Fatalf("busy: %+v %v calls=%d", sum, err, e.gen.count())
	}
	for i, q := range queries {
		if n := e.count(q); n != before[i] {
			t.Errorf("busy changed %s: %d -> %d", q, before[i], n)
		}
	}
}
