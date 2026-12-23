package morpheus

import (
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/storage"
	"time"
)

type solP24FailAccept struct {
	DriverStore
	calls int
}

func (s *solP24FailAccept) AcceptAttemptResult(ctx context.Context, a model.Auth, r model.AttemptResult, p []byte, f model.ClaimToken) (storage.AcceptOutcome, error) {
	s.calls++
	if s.calls == 1 {
		return storage.AcceptOutcome{}, errors.New("synthetic transient precommit failure")
	}
	return s.DriverStore.AcceptAttemptResult(ctx, a, r, p, f)
}
func TestSolP24DriverMustFinalizeKnownResult(t *testing.T) {
	e := newEnv(t, true)
	st := &solP24FailAccept{DriverStore: e.st}
	ex := e.exec(st, "sol-driver", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Run(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	totals := e.totals(e.job)
	if totals.OpenReservedPico != 0 || totals.MeteredPicoUSD != 4*777 {
		t.Fatalf("driver discarded known result instead of bounded Finalize: calls=%d accept=%d sum=%+v ledger=%+v", e.gen.count(), st.calls, sum, totals)
	}
}

type solP24StopSecond struct {
	DriverStore
	n int
}

func (s *solP24StopSecond) EnsureWork(ctx context.Context, a model.Auth, j string, w model.WorkSpec) (model.WorkRecord, bool, error) {
	s.n++
	if s.n == 2 {
		return model.WorkRecord{}, false, errors.New("synthetic stop before second EnsureWork")
	}
	return s.DriverStore.EnsureWork(ctx, a, j, w)
}
func TestSolP24StatusMustCountUnstartedWindows(t *testing.T) {
	e := newEnv(t, false)
	st := &solP24StopSecond{DriverStore: e.st}
	ex := e.exec(st, "sol-driver", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Run(e.ctx)
	if err == nil {
		t.Fatal("fixture did not stop")
	}
	rs, err := sqlite.OpenReadOnly(e.ctx, e.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	snap, err := rs.ReadJobSnapshot(e.ctx, pa, e.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := report.BuildReport(snap, report.ReportMeta{Command: "status", GeneratedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status == "ok" || len(rep.Holes) == 0 || rep.Scope.Windows != len(e.cr.Windows) {
		t.Fatalf("unfinished source reported complete: actual windows=%d reported=%d status=%s holes=%+v", len(e.cr.Windows), rep.Scope.Windows, rep.Status, rep.Holes)
	}
}

type solP24NoRaw struct{ DriverStore }

func (s solP24NoRaw) ReadSlice(context.Context, model.Auth, model.WindowSlice) ([]byte, error) {
	return nil, errors.New("synthetic raw slice read unavailable")
}
func TestSolP24ResumeMustRouteDurableBeforeRecut(t *testing.T) {
	e := newEnv(t, false)
	ex := e.exec(e.st, "sol-driver", true, func(c *Config) { c.Apply = e.st })
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Run(e.ctx)
	if err != nil || sum.Applied != 4 {
		t.Fatalf("setup: %+v %v", sum, err)
	}
	st := solP24NoRaw{DriverStore: e.st}
	pure := e.exec(st, "sol-resume", false, func(c *Config) { c.Apply = e.st })
	// Direct committed replay is lawful and needs no raw-slice reads.
	we := model.WorkEpoch{WorkKey: model.WorkKey("a", pa.Principal, conv, e.cr.Windows[0].Key, e.cfg.ID()), Epoch: 1}
	if r, err := pure.ApplyWindow(e.ctx, e.job.ID, we); err != nil || r.Disposition != ApplyDone {
		t.Fatalf("direct replay: %+v %v", r, err)
	}
	d, err = NewDriver(pure, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err = d.Resume(e.ctx)
	if err != nil || sum.Applied != 4 {
		t.Fatalf("durable replay blocked by live recut: %+v %v", sum, err)
	}
}

type solP24LeaseGap struct {
	DriverStore
	n        int
	acquired bool
	job      string
}

func (s *solP24LeaseGap) EnsureWork(ctx context.Context, a model.Auth, j string, w model.WorkSpec) (model.WorkRecord, bool, error) {
	s.n++
	if s.n == 2 {
		// The pause must outlast LeaseTTL, or the test proves nothing.
		time.Sleep(3 * time.Second)
		_, err := s.DriverStore.AcquireProcessingLease(ctx, a, j, "second-owner", time.Second)
		s.acquired = err == nil
	}
	return s.DriverStore.EnsureWork(ctx, a, j, w)
}
func TestSolP24JobLeaseMustCoverInterwindowGap(t *testing.T) {
	e := newEnv(t, false)
	st := &solP24LeaseGap{DriverStore: e.st}
	ex := e.exec(st, "sol-driver", true, func(c *Config) {
		c.Apply = e.st
		c.LeaseTTL = 2 * time.Second
		c.Heartbeat = 100 * time.Millisecond
	})
	d, err := NewDriver(ex, st, DriverConfig{Auth: pa, Space: "a", JobID: e.job.ID})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := d.Run(e.ctx)
	if st.acquired {
		t.Fatalf("other owner acquired job while driver still running: %+v err=%v", sum, err)
	}
}
