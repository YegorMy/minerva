package morpheus

import (
	"context"
	"fmt"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

func (e *Executor) unsupported() (RunResult, bool, error) {
	if e.cfg.Explicit != RetryNone {
		r, err := refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
		return r, true, err
	}
	if e.gen == nil || e.ps == nil || e.tmpl == nil {
		r, err := refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
		return r, true, err
	}
	return RunResult{}, false, nil
}

// RunWindow is the fresh path: one Generator call on the exact captured bytes, never a retry.
// A window that already has durable attempts is driven from that state instead (no dispatch).
func (e *Executor) RunWindow(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	if r, bad, err := e.unsupported(); bad {
		return r, err
	}
	if e.gen.Profile().Kind == "openai-batch" {
		return refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	return e.drive(ctx, jobID, we, true, false)
}

// Resume completes a window from durable state only: no Generator call, no recapture.
func (e *Executor) Resume(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return e.drive(ctx, jobID, we, false, false)
}

// Only the opted-in Driver may repeat a transport-unknown call. The durable count
// and the pinned two-call budget rule out a third call across restarts.
func (e *Executor) retryUnknownTransport(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return e.drive(ctx, jobID, we, false, true)
}

// jobWork is everything loaded about the window before routing.
type jobWork struct {
	job      model.JobRecord
	work     model.WorkRecord
	attempts []model.AttemptRecord
	selected string
}

func (e *Executor) load(ctx context.Context, jobID string, we model.WorkEpoch) (jobWork, error) {
	if err := we.Validate(); err != nil {
		return jobWork{}, err
	}
	job, err := e.st.LoadJob(ctx, e.auth, jobID)
	if err != nil {
		return jobWork{}, err
	}
	wd, err := e.st.LoadWork(ctx, e.auth, we.WorkKey)
	if err != nil {
		return jobWork{}, err
	}
	if wd.Work.ConfigID != job.ConfigID {
		return jobWork{}, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if wd.Work.CurrentEpoch != we.Epoch {
		return jobWork{}, &model.StaleError{Reason: model.ReasonSupersededEpoch}
	}
	jw := jobWork{job: job, work: wd.Work}
	for _, ep := range wd.Epochs {
		if ep.Epoch == we.Epoch {
			jw.attempts, jw.selected = ep.Attempts, ep.SelectedAttemptID
		}
	}
	return jw, nil
}

func (e *Executor) drive(ctx context.Context, jobID string, we model.WorkEpoch, fresh, retry bool) (RunResult, error) {
	if !e.claimWork(we.WorkKey) {
		return RunResult{Disposition: DispBusy}, nil
	}
	defer e.releaseWork(we.WorkKey)
	jw, err := e.load(ctx, jobID, we)
	if err != nil {
		return refusedBy(err, "")
	}
	if len(jw.attempts) == 0 && jw.selected == "" {
		if !fresh {
			return refusedBy(fmt.Errorf("morpheus: nothing durable to resume: %w", model.ErrNotFound), "")
		}
		return e.fresh(ctx, jw, we)
	}
	if retry && jw.selected == "" && jw.job.Budget.Mode == model.BudgetMetered && jw.job.Budget.MaxCallsPerWork == 2 && len(jw.attempts) == 1 {
		a := jw.attempts[0]
		if a.JobID == jobID && a.N == 1 && a.Status == "unknown" && a.ErrorCode == string(runner.CodeTransport) {
			if r, bad, err := e.unsupported(); bad {
				return r, err
			}
			return e.fresh(ctx, jw, we)
		}
	}
	return e.durable(ctx, jw, we)
}

func (e *Executor) outcomeResult(ctx context.Context, we model.WorkEpoch) (RunResult, error) {
	o, err := e.st.LoadOutcome(ctx, e.auth, we)
	if err != nil {
		return refusedBy(err, "")
	}
	r := RunResult{Disposition: DispDone, Outcome: o}
	if o.Class == model.OutcomeUnknown {
		r.Disposition = DispNeedsRecover
	}
	return r, nil
}

// durable routes a window with durable state; it never dispatches.
func (e *Executor) durable(ctx context.Context, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	o, err := e.st.LoadOutcome(ctx, e.auth, we)
	if err != nil {
		return refusedBy(err, "")
	}
	switch o.Class {
	case model.OutcomeEmpty, model.OutcomeAllRejected, model.OutcomePartial, model.OutcomeMapped, model.OutcomeStale, model.OutcomeDenied, model.OutcomeUnavailable,
		model.OutcomeFailed, model.OutcomeCancelled, model.OutcomeSchemaInvalid:
		return RunResult{Disposition: DispDone, Outcome: o}, nil
	case model.OutcomeUnknown:
		return RunResult{Disposition: DispNeedsRecover, Outcome: o}, nil
	case model.OutcomeSelected:
		return e.withSession(ctx, jw, we, func(s *session) (RunResult, error) { return e.postSelected(ctx, s, jw, we) })
	}
	last := jw.attempts[len(jw.attempts)-1]
	switch {
	case last.Status == "queued":
		return RunResult{Disposition: DispNeedsRecover, Outcome: o, Reason: model.ReasonBatchPending}, nil
	case last.Status == "intent":
		if last.JobID != jw.job.ID {
			return RunResult{Disposition: DispBusy, Outcome: o}, nil // another job holds the dispatch claim
		}
		s, err := e.begin(ctx, jw.job.ID)
		if err != nil {
			if isBusy(err) {
				return RunResult{Disposition: DispBusy, Outcome: o}, nil
			}
			return refusedBy(err, "")
		}
		s.close()
		return e.outcomeResult(ctx, we) // taking the lease turns a dead intent into unknown
	case last.Status == "ok" && last.Accepted:
		return e.withSession(ctx, jw, we, func(s *session) (RunResult, error) { return e.postAccepted(ctx, s, jw, we, last) })
	}
	return RunResult{Disposition: DispNeedsRecover, Outcome: o, Reason: model.ReasonCode(last.Disposition)}, nil
}

func (e *Executor) withSession(ctx context.Context, jw jobWork, we model.WorkEpoch, f func(*session) (RunResult, error)) (RunResult, error) {
	s, err := e.begin(ctx, jw.job.ID)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		return refusedBy(err, "")
	}
	defer s.close()
	return f(s)
}
