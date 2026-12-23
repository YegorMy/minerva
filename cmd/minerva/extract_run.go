package main

// Production wiring of `extract run|resume|status`: open the store, build the Executor and the
// Driver, run, then read the durable state back in one read-only snapshot and build the report.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
)

// cliAuth is the identity of the local operator, as in every other data command.
var cliAuth = model.Auth{Principal: "local-owner", Owner: true, Writable: true}

// subscriptionPrice is the price seam of a subscription budget: no money, calls are counted.
type subscriptionPrice struct{}

func (subscriptionPrice) PriceTableID() string                                  { return "" }
func (subscriptionPrice) Reserve(runner.Profile, runner.Request) (int64, error) { return 0, nil }
func (subscriptionPrice) Cost(runner.Profile, runner.Usage) (int64, bool)       { return 0, false }

func prodRun(ctx context.Context, req extractRequest, progress io.Writer) (report.Report, error) {
	if req.Command == "resume" {
		if _, err := os.Stat(filepath.Join(req.DataDir, "minerva.db")); err != nil {
			return report.Report{}, &refusal{msg: "no Minerva database in the data directory"}
		}
	}
	jobID, err := prodDrive(ctx, req, progress)
	if err != nil {
		return report.Report{}, err
	}
	req.JobID = jobID
	return prodStatus(ctx, req)
}

// prodDrive opens the write store, drives the job and closes the store.
func prodDrive(ctx context.Context, req extractRequest, progress io.Writer) (string, error) {
	st, err := openExtractStore(ctx, req.DataDir)
	if err != nil {
		return "", err
	}
	defer st.Close()
	_, d, err := extractDriver(ctx, st, req)
	if err != nil {
		return "", err
	}
	var sum morpheus.JobSummary
	if req.Command == "run" {
		sum, err = d.Run(ctx)
	} else {
		sum, err = d.Resume(ctx)
	}
	if progress != nil && sum.JobID != "" {
		fmt.Fprintf(progress, "extract: job %s windows=%d dispatched=%d applied=%d skipped_sources=%d held=%d unconfirmed=%d lease_lost=%t\n", sum.JobID, sum.Windows, sum.Dispatch, sum.Applied, len(sum.Skipped), len(sum.Held), sum.Unconfirmed, sum.LeaseLost)
	}
	return sum.JobID, err
}

// openExtractStore is shared by synchronous extraction and batch hosts.
func openExtractStore(ctx context.Context, data string) (*sqlite.Store, error) {
	blobs, err := blobfs.New(filepath.Join(data, "blobs"))
	if err != nil {
		return nil, err
	}
	return sqlite.Open(ctx, data, blobs)
}

func extractDriver(ctx context.Context, st *sqlite.Store, req extractRequest) (*morpheus.Executor, *morpheus.Driver, error) {
	var gen morpheus.Generator
	var tmpl *morpheus.RequestTemplate
	var ps morpheus.PriceSeam
	if req.Config != nil {
		gen, tmpl = req.Generator, &req.Config.Template
	}
	switch {
	case req.Price != nil:
		ps = req.Price
	case req.Budget != nil && req.Budget.Mode == model.BudgetSubscription:
		ps = subscriptionPrice{}
	}
	ex, err := morpheus.New(cliAuth, st, gen, ps, nil, morpheus.Config{Owner: fmt.Sprintf("minerva-cli-%d", os.Getpid()), Template: tmpl, Apply: st, CallTimeout: req.CallTimeout, LeaseTTL: req.LeaseTTL})
	if err != nil {
		return nil, nil, err
	}
	dc := morpheus.DriverConfig{Auth: cliAuth, Space: req.Space, JobID: req.JobID, Concurrency: req.Concurrency}
	if req.Command == "run" {
		cfg := req.Config.Config
		spec := model.JobSpec{SpaceID: req.Space, Principal: cliAuth.Principal, Config: cfg, ConfigID: cfg.ID(), Scope: req.Scope, LedgerID: req.LedgerID, Budget: *req.Budget}
		if req.Price != nil {
			spec.PriceTableID = req.Price.PriceTableID()
		}
		if err := spec.Validate(); err != nil {
			return nil, nil, err
		}
		dc.Spec = &spec
	} else if err := checkPins(ctx, st, req); err != nil {
		return nil, nil, err
	}
	d, err := morpheus.NewDriver(ex, st, dc)
	if err != nil {
		return nil, nil, err
	}
	return ex, d, nil
}

// checkPins compares the explicit overrides of a resume with the stored pins of the job.
func checkPins(ctx context.Context, st *sqlite.Store, req extractRequest) error {
	job, err := st.LoadJob(ctx, cliAuth, req.JobID)
	if err != nil {
		return err
	}
	if job.SpaceID != req.Space {
		return model.ErrDenied
	}
	mismatch := model.Reasoned(model.ErrInvalid, model.ReasonConfigMismatch)
	if req.Config != nil && req.Config.Config.ID() != job.ConfigID {
		return mismatch
	}
	if req.LedgerID != "" && req.LedgerID != job.LedgerID {
		return mismatch
	}
	if req.Price != nil && req.Price.PriceTableID() != job.PriceTableID {
		return mismatch
	}
	if b := req.Budget; b != nil {
		if b.Mode != job.Budget.Mode || b.MaxCallsPerWork != job.Budget.MaxCallsPerWork {
			return mismatch
		}
		if !sameCap(b.MaxUnknownAttempts, job.Budget.MaxUnknownAttempts) {
			return mismatch
		}
		if b.MaxCalls != nil && (job.Budget.MaxCalls == nil || *b.MaxCalls != *job.Budget.MaxCalls) {
			return mismatch
		}
		if b.MaxMeteredPico != nil && (job.Budget.MaxMeteredPico == nil || *b.MaxMeteredPico != *job.Budget.MaxMeteredPico) {
			return mismatch
		}
	}
	return nil
}

func sameCap(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// prodStatus reads one consistent read-only snapshot and builds the report from it.
func prodStatus(ctx context.Context, req extractRequest) (report.Report, error) {
	rs, err := sqlite.OpenReadOnly(ctx, req.DataDir, nil)
	if err != nil {
		if errors.Is(err, model.ErrInvalid) {
			return report.Report{}, &refusal{msg: err.Error()} // the store's refusals are written by Minerva
		}
		return report.Report{}, err
	}
	defer rs.Close()
	snap, err := rs.ReadJobSnapshot(ctx, cliAuth, req.JobID)
	if err != nil {
		return report.Report{}, err
	}
	if snap.Job.SpaceID != req.Space {
		return report.Report{}, model.ErrDenied
	}
	meta := report.ReportMeta{Command: req.Command, GeneratedAt: req.Now}
	if req.Config != nil && len(req.Config.Freeze) > 0 {
		f := string(req.Config.Freeze)
		meta.DeclaredFreeze = &f
	}
	return report.BuildReport(snap, meta)
}
