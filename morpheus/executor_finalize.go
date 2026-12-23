package morpheus

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

// verifyPending binds a pending result to the persisted attempt: the attempt ID repeats
// consistently, the attempt exists in the named (possibly old) epoch of the named work, it was
// admitted by the job named in Processing, and the price table is the one pinned by THAT job.
// An old epoch or a lost lease do not matter: late accounting stays allowed.
func (e *Executor) verifyPending(ctx context.Context, p model.PendingFinalize) (model.AttemptRecord, error) {
	mismatch := func() (model.AttemptRecord, error) {
		return model.AttemptRecord{}, fmt.Errorf("morpheus: pending result does not match its persisted attempt: %w", model.ErrConflict)
	}
	if err := p.WorkEpoch.Validate(); err != nil {
		return model.AttemptRecord{}, err
	}
	if p.AttemptID == "" || p.Result.AttemptID != p.AttemptID {
		return mismatch()
	}
	wd, err := e.st.LoadWork(ctx, e.auth, p.WorkEpoch.WorkKey)
	if err != nil {
		return model.AttemptRecord{}, err
	}
	var att model.AttemptRecord
	found := false
	for _, ep := range wd.Epochs {
		if ep.Epoch != p.WorkEpoch.Epoch {
			continue
		}
		for _, a := range ep.Attempts {
			if a.ID == p.AttemptID {
				att, found = a, true
			}
		}
	}
	if !found || att.WorkEpoch != p.WorkEpoch || att.JobID == "" || att.JobID != p.Processing.JobID {
		return mismatch()
	}
	job, err := e.st.LoadJob(ctx, e.auth, att.JobID)
	if err != nil {
		return model.AttemptRecord{}, err
	}
	if p.PriceTableID != job.PriceTableID {
		return model.AttemptRecord{}, model.Reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	}
	return att, nil
}

// Finalize repeats the identical acceptance of an unconfirmed result, bounded, on a context
// that survives cancellation. It never dispatches and never reprices. A definite storage
// refusal is returned as such; only an ambiguous failure stays pending. A confirmed write
// returns the verified identity and the durable outcome: it is accounting, not completion of
// the window (an unknown outcome stays needs_recover, a selected output still needs Resume).
func (e *Executor) Finalize(ctx context.Context, p model.PendingFinalize) (RunResult, error) {
	cctx, cancel := e.cleanupCtx(ctx)
	defer cancel()
	var att model.AttemptRecord
	var err error
	for i := 0; i < e.cfg.Cleanup.MaxAttempts; i++ {
		if i > 0 {
			select {
			case <-cctx.Done():
			case <-time.After(e.cfg.Cleanup.Backoff):
			}
		}
		if att, err = e.verifyPending(cctx, p); err == nil || definiteRefusal(err) || cctx.Err() != nil {
			break
		}
	}
	if err != nil {
		if definiteRefusal(err) {
			return refusedBy(err, "")
		}
		// identity could not be verified (transient read failure or deadline): nothing was
		// written, the exact pending stays available
		pend := p
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: p.WorkEpoch}, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	we := att.WorkEpoch
	last := errors.New("morpheus: finalize not attempted")
	var out storage.AcceptOutcome
	for i := 0; i < e.cfg.Cleanup.MaxAttempts && cctx.Err() == nil; i++ {
		if i > 0 {
			select {
			case <-cctx.Done():
			case <-time.After(e.cfg.Cleanup.Backoff):
			}
			if cctx.Err() != nil {
				break
			}
		}
		if p.Result.Status == "ok" {
			out, last = e.st.AcceptAttemptResult(cctx, e.auth, p.Result, p.Payload, p.Fence)
		} else {
			last = e.st.FinishAttempt(cctx, e.auth, p.Result, p.Fence)
		}
		if last == nil {
			break
		}
		if definiteRefusal(last) {
			r, err := refusedBy(last, "")
			r.Outcome.WorkEpoch = we
			pend := p
			r.Pending = &pend
			return r, err
		}
	}
	if last != nil {
		pend := p
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: we}, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	if p.Result.Status == "ok" && !out.Accepted {
		r, err := unacceptedRefusal(out.Disposition)
		r.Outcome.WorkEpoch = we
		return r, err
	}
	o, lerr := e.st.LoadOutcome(cctx, e.auth, we)
	if lerr != nil {
		// the accounting write is confirmed; only the read-back failed
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: we}}, nil
	}
	return RunResult{Disposition: dispositionOf(o), Outcome: o}, nil
}
