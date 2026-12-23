package morpheus

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
)

func retryDriver(t *testing.T, e *env, job model.JobRecord, ex *Executor, enabled bool) *Driver {
	t.Helper()
	d, err := NewDriver(ex, e.st, DriverConfig{Auth: pa, Space: "a", JobID: job.ID, RetryUnknownTransportOnce: enabled})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func retryReport(t *testing.T, e *env, job model.JobRecord) report.Report {
	t.Helper()
	ro, err := sqlite.OpenReadOnly(e.ctx, e.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	snap, err := ro.ReadJobSnapshot(e.ctx, pa, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	r, err := report.BuildReport(snap, report.ReportMeta{Command: "status", GeneratedAt: time.Unix(0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func retryJob(e *env, cap int64) model.JobRecord {
	return e.newJob("retry-ledger", model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(cap), MaxCallsPerWork: 2})
}

func TestTransportRetryOnceKeepsBothAttemptAccountingAndNeverMakesAThirdCall(t *testing.T) {
	for _, unknowns := range []int{1, 2} {
		t.Run(map[int]string{1: "retry succeeds", 2: "second unknown remains a hole"}[unknowns], func(t *testing.T) {
			e := newEnv(t, true)
			job := retryJob(e, 1_000_000)
			e.gen.build = func(req runner.Request) runner.Result {
				if e.gen.count() <= unknowns {
					e.ps.costOK = false
					return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeTransport}
				}
				e.ps.costOK = true
				return resultOf(req, runner.StatusOK, outputFor(req, "good"))
			}
			ex := e.exec(e.st, "retry", true, func(c *Config) { c.Apply = e.st })
			d := retryDriver(t, e, job, ex, true)
			if _, err := d.Run(e.ctx); err != nil {
				t.Fatal(err)
			}
			n := len(e.cr.Windows)
			if e.gen.count() != n+1 {
				t.Fatalf("calls=%d want=%d", e.gen.count(), n+1)
			}
			a, b := e.gen.req(0), e.gen.req(1)
			fa, _ := runner.Fingerprint(a, e.gen.Profile())
			fb, _ := runner.Fingerprint(b, e.gen.Profile())
			if a.TaskID != b.TaskID || a.AttemptID == b.AttemptID || a.Input != b.Input || fa != fb {
				t.Fatal("retry changed the pinned request")
			}
			wantKnown := int64(n+1-unknowns) * e.ps.cost
			totals := e.totals(job)
			if totals.MeteredPicoUSD != wantKnown || totals.UnknownReservedPico != int64(unknowns)*e.ps.reserve || totals.OpenReservedPico != 0 {
				t.Fatalf("reserve released or charged twice: %+v", totals)
			}
			r := retryReport(t, e, job)
			if r.Counts.TransportRetries != 1 || r.Counts.ByClass["unknown"] != unknowns-1 {
				t.Fatalf("retry/hole counts: %+v", r.Counts)
			}
			d = retryDriver(t, e, job, e.exec(e.st, "replay", true, func(c *Config) { c.Apply = e.st }), true)
			for _, resume := range []bool{true, false} {
				var err error
				if resume {
					_, err = d.Resume(e.ctx)
				} else {
					_, err = d.Run(e.ctx)
				}
				if err != nil || e.gen.count() != n+1 || e.totals(job) != totals {
					t.Fatalf("replay paid again: %v", err)
				}
			}
		})
	}
}

func TestTransportRetryRestartsAfterTheFirstUnknownCommit(t *testing.T) {
	e := newEnv(t, true)
	job := retryJob(e, 1_000_000)
	e.gen.build = func(req runner.Request) runner.Result {
		if e.gen.count() == 1 {
			e.ps.costOK = false
			return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeTransport}
		}
		e.ps.costOK = true
		return resultOf(req, runner.StatusOK, outputFor(req, "good"))
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	st := newChaos(e.st)
	st.after["FinishAttempt"] = func(err error) error { cancel(); return err }
	d := retryDriver(t, e, job, e.exec(st, "before", true), true)
	if _, err := d.Run(ctx); !errors.Is(err, context.Canceled) || e.gen.count() != 1 {
		t.Fatalf("first unknown commit: %v calls=%d", err, e.gen.count())
	}
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(e.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e.st, err = sqlite.Open(e.ctx, e.root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	changed := e.exec(e.st, "changed", true, func(c *Config) { c.Template.Limits.MaxOutputTokens = 1024 })
	sum, err := retryDriver(t, e, job, changed, true).Resume(e.ctx)
	if err != nil || sum.Refusals[model.ReasonFingerprintMismatch] != 1 || e.gen.count() != 1 || e.totals(job).UnknownReservedPico != e.ps.reserve {
		t.Fatalf("changed request reached retry: %v calls=%d", err, e.gen.count())
	}
	d = retryDriver(t, e, job, e.exec(e.st, "after", true, func(c *Config) { c.Apply = e.st }), true)
	for i := 0; i < 2; i++ {
		if _, err := d.Resume(e.ctx); err != nil || e.gen.count() != 2 {
			t.Fatalf("restart: %v calls=%d", err, e.gen.count())
		}
	}
	totals := e.totals(job)
	if totals.UnknownReservedPico != e.ps.reserve || totals.MeteredPicoUSD != e.ps.cost || retryReport(t, e, job).Counts.TransportRetries != 1 {
		t.Fatalf("restart lost accounting: %+v", totals)
	}
}

func TestTransportRetryIsOptInAndDoesNotRepeatOtherOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  runner.Status
		code    runner.ErrorCode
		enabled bool
	}{
		{"default", runner.StatusUnknown, runner.CodeTransport, false},
		{"deadline", runner.StatusUnknown, runner.CodeUnknownOutcome, true},
		{"lease unknown", runner.StatusUnknown, "lease_expired", true},
		{"failed transport", runner.StatusFailed, runner.CodeTransport, true},
		{"refusal", runner.StatusFailed, runner.CodeRefusal, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, true)
			job := retryJob(e, 1_000_000)
			e.ps.costOK = false
			e.gen.build = func(runner.Request) runner.Result { return runner.Result{Status: tc.status, ErrorCode: tc.code} }
			d := retryDriver(t, e, job, e.exec(e.st, "no-repeat", true), tc.enabled)
			if _, err := d.Run(e.ctx); err != nil || e.gen.count() != len(e.cr.Windows) {
				t.Fatalf("unexpected repeat: %v calls=%d", err, e.gen.count())
			}
		})
	}
}

func TestTransportRetryCannotReuseTheFirstUnknownReserve(t *testing.T) {
	e := newEnv(t, true)
	job := retryJob(e, 1500) // one 1000 reserve fits; the retry's separate 1000 does not
	e.ps.costOK = false
	e.gen.build = func(runner.Request) runner.Result {
		return runner.Result{Status: runner.StatusUnknown, ErrorCode: runner.CodeTransport}
	}
	d := retryDriver(t, e, job, e.exec(e.st, "cap", true), true)
	if _, err := d.Run(e.ctx); err != nil || e.gen.count() != 1 || e.totals(job).UnknownReservedPico != 1000 || retryReport(t, e, job).Counts.TransportRetries != 0 {
		t.Fatalf("retry used consumed reserve: %v calls=%d totals=%+v", err, e.gen.count(), e.totals(job))
	}
}

func TestTransportRetryRequiresThePinnedTwoCallBudget(t *testing.T) {
	e := newEnv(t, true) // the general fixture has MaxCallsPerWork=3
	d := retryDriver(t, e, e.job, e.exec(e.st, "wrong-budget", true), true)
	if _, err := d.Run(e.ctx); model.ReasonOf(err) != model.ReasonUnsupportedMode || e.gen.count() != 0 {
		t.Fatalf("unapproved call budget admitted: %v", err)
	}
}
