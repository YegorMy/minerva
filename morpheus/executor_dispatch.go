package morpheus

import (
	"context"
	"errors"
	"strconv"

	"github.com/YegorMy/minerva/extraction/segment"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

func attemptID(we model.WorkEpoch) string {
	return sha([]byte("morpheus-dispatch/1|" + we.WorkKey + "|" + strconv.FormatInt(we.Epoch, 10)))
}

func (e *Executor) preflight(job model.JobRecord) (runner.Profile, error) {
	cfg := job.Config
	if err := checkSemantic(cfg); err != nil {
		return runner.Profile{}, err
	}
	prof := e.gen.Profile()
	if model.RunnerProfileDigest(prof) != cfg.RunnerProfileID || model.RunnerProfileDigest(cfg.RunnerProfile) != cfg.RunnerProfileID {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if sha([]byte(e.tmpl.Instructions)) != cfg.PromptSHA256 {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if e.tmpl.Limits.MaxTotalTokens != 0 || e.tmpl.Limits.MaxCost != "" {
		return prof, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	cs, err := runner.CompileSchema(e.tmpl.Schema)
	if err != nil {
		return prof, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	if sha(cs.Canonical()) != cfg.SchemaSHA256 {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if cfg.SegmentationSpec != segment.SpecSHA256() || cfg.WireFormat != model.WireFormatVersion {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if job.Budget.Mode == model.BudgetMetered && e.ps.PriceTableID() != job.PriceTableID {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	}
	return prof, nil
}

type dispatchRequest struct {
	capture     model.WindowCapture
	request     runner.Request
	fingerprint string
	reserve     int64
	haveCapture bool
}

// prepareRequest shares the exact capture, request, profile and price checks of
// synchronous execution and asynchronous batch preparation. It reserves no money.
func (e *Executor) prepareRequest(ctx context.Context, jw jobWork, we model.WorkEpoch) (dispatchRequest, error) {
	job := jw.job
	prof, err := e.preflight(job)
	if err != nil {
		return dispatchRequest{}, err
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	have := err == nil
	switch {
	case have:
		if cp.Window.Key != jw.work.WindowKey || cp.ConfigID != job.ConfigID {
			return dispatchRequest{}, model.Reasoned(model.ErrConflict, model.ReasonCaptureMismatch)
		}
	case errors.Is(err, model.ErrNotFound):
		if len(jw.attempts) != 0 {
			return dispatchRequest{}, err // retry must use the original capture, never recut
		}
		if cp, err = e.buildWindow(ctx, jw, we); err != nil {
			return dispatchRequest{}, err
		}
	default:
		return dispatchRequest{}, model.Reasoned(err, model.ReasonRawUnavailable)
	}
	req := runner.Request{TaskID: we.WorkKey, AttemptID: attemptID(we), Instructions: e.tmpl.Instructions, Input: string(cp.Input),
		Schema: append([]byte(nil), e.tmpl.Schema...), Limits: e.tmpl.Limits}
	if len(jw.attempts) != 0 {
		req.AttemptID = sha([]byte("morpheus-transport-retry/1|" + jw.attempts[0].ID))
	}
	if _, _, err := runner.Prepare(req); err != nil {
		return dispatchRequest{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	fp, err := runner.Fingerprint(req, prof)
	if err != nil {
		return dispatchRequest{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	reserve, rerr := e.ps.Reserve(prof, req)
	if rerr != nil || reserve < 0 || (job.Budget.Mode == model.BudgetMetered && reserve <= 0) {
		return dispatchRequest{}, model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
	}
	return dispatchRequest{cp, req, fp, reserve, have}, nil
}

func (e *Executor) fresh(ctx context.Context, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	dp, err := e.prepareRequest(ctx, jw, we)
	if err != nil {
		return refusedBy(err, "")
	}
	job, prof := jw.job, e.gen.Profile()
	cp, req, fp, reserve, have := dp.capture, dp.request, dp.fingerprint, dp.reserve, dp.haveCapture
	s, err := e.begin(ctx, job.ID)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		return refusedBy(err, "")
	}
	defer s.close()
	guard := cp.Guard
	if !have {
		ref, err := e.st.CaptureWindow(ctx, e.auth, job.ID, cp)
		if err != nil {
			return refusedBy(err, "")
		}
		guard = ref.Guard
	}
	claim, err := e.st.AdmitAndClaimFenced(ctx, e.auth, s.fence, model.AdmitRequest{WorkEpoch: we, AttemptID: req.AttemptID, Fingerprint: fp, ReservePicoUSD: reserve, Guard: guard})
	if err != nil {
		switch {
		case model.ReasonOf(err) == model.ReasonClaimHeld:
			return RunResult{Disposition: DispBusy}, nil
		case isFenceLoss(err):
			return refusedBy(err, model.ReasonLeaseLost)
		}
		return refusedBy(err, "")
	}
	if claim.Attempt.Status != "intent" {
		jw2, lerr := e.load(ctx, job.ID, we)
		if lerr != nil {
			return refusedBy(lerr, "")
		}
		return e.durable(ctx, jw2, we) // an earlier admission of this attempt: never dispatch twice
	}

	callCtx, cancelCall := context.WithTimeout(ctx, e.cfg.CallTimeout)
	res, rerr2 := e.gen.Run(callCtx, req)
	if res.Status == "" && rerr2 != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		// the per-call deadline hit a dispatched call: an unknown outcome, never a known failure
		res.Status, res.ErrorCode = runner.StatusUnknown, runner.CodeUnknownOutcome
	}
	cancelCall()
	ar, payload := e.attemptResult(prof, req, res, rerr2)
	pend := model.PendingFinalize{WorkEpoch: we, AttemptID: ar.AttemptID, Fence: claim.Token, Processing: s.fence, Result: ar, Payload: payload, PriceTableID: job.PriceTableID}

	cctx, cancel := e.cleanupCtx(ctx)
	defer cancel()
	var out struct {
		accepted bool
		disp     model.ReasonCode
	}
	var aerr error
	if ar.Status == "ok" {
		o, err := e.st.AcceptAttemptResult(cctx, e.auth, ar, payload, claim.Token)
		aerr, out.accepted, out.disp = err, o.Accepted, o.Disposition
	} else {
		aerr = e.st.FinishAttempt(cctx, e.auth, ar, claim.Token)
	}
	if aerr != nil {
		if definiteRefusal(aerr) {
			r, err := refusedBy(aerr, "") // the measured result stays available for a lawful recovery
			r.Pending = &pend
			return r, err
		}
		return RunResult{Disposition: DispNeedsRecover, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	if ar.Status != "ok" {
		return e.outcomeResult(cctx, we)
	}
	if !out.accepted {
		return unacceptedRefusal(out.disp)
	}
	return e.publish(ctx, s, job, we, ar.AttemptID, ar.OutputSHA, payload, claim.Token, cp.Window, homeOf(cp.Input))
}

// definiteRefusal tells a storage answer that refused the write (and would refuse it again)
// from an ambiguous failure (lost reply, transport, cancellation, commit unknown).
func definiteRefusal(err error) bool {
	for _, c := range []error{model.ErrDenied, model.ErrInvalid, model.ErrConflict, model.ErrNotFound, model.ErrStale, model.ErrDeleted} {
		if errors.Is(err, c) {
			return true
		}
	}
	return false
}

// unacceptedRefusal maps an AcceptOutcome with Accepted=false to its refusal.
func unacceptedRefusal(disp model.ReasonCode) (RunResult, error) {
	switch disp {
	case model.ReasonGuardSourceDenied:
		return refusal(model.ErrDenied, disp)
	case model.ReasonSourceTombstoned:
		return refusal(model.ErrDeleted, disp)
	case model.ReasonDiscardedDup:
		return refusal(model.ErrConflict, disp)
	}
	return refusal(model.ErrConflict, model.ReasonLeaseLost) // late_unselected: the claim was taken over
}

// provenNoCall is the Runner's own evidence that nothing reached a provider: a cancelled or
// failed result with a known zero count of provider requests, whether the Backend was entered
// (AdapterAttempts=1, cancelled before sending) or not (AdapterAttempts=0). A cancelled context
// alone, an unknown status or an absent counter is not such evidence.
//
// A typed billing basis is stricter: a counter of zero is read as a no-call only when the basis
// itself says so (valid free_proven/no_request). An uncertain, invalid or contradicting basis
// is never overridden by the counter; the price seam decides and the reserve stays held.
func provenNoCall(status string, u runner.Usage) bool {
	if b := u.Billing; b != nil && (b.Validate() != nil || b.Certainty != runner.BillingFreeProven || b.Evidence != runner.EvidenceNoRequest) {
		return false
	}
	return (status == "cancelled" || status == "failed") && u.ProviderRequests != nil && *u.ProviderRequests == 0
}

func (e *Executor) attemptResult(prof runner.Profile, req runner.Request, res runner.Result, rerr error) (model.AttemptResult, []byte) {
	ar := model.AttemptResult{AttemptID: req.AttemptID, Usage: res.Usage, ErrorCode: string(res.ErrorCode)}
	switch res.Status {
	case runner.StatusOK:
		ar.Status = "ok"
	case runner.StatusFailed:
		ar.Status = "failed"
	case runner.StatusCancelled:
		ar.Status = "cancelled"
	default:
		ar.Status = "unknown"
	}
	if rerr != nil && res.Status == "" {
		ar.Status, ar.ErrorCode = "failed", string(runner.CodeInvalidRequest)
	}
	var payload []byte
	if ar.Status == "ok" {
		payload = []byte(res.Payload)
		if len(payload) == 0 {
			ar.Status, ar.ErrorCode = "failed", string(runner.CodeMalformedResponse)
			payload = nil
		} else {
			ar.OutputSHA = sha(payload)
			ar.ErrorCode = ""
		}
	}
	switch {
	case provenNoCall(ar.Status, res.Usage):
		zero := int64(0)
		ar.Cost = &zero // a proven no-call is a known zero spend, not an unknown one
	default:
		if c, ok := e.ps.Cost(prof, res.Usage); ok {
			ar.Cost = &c
		}
	}
	return ar, payload
}
