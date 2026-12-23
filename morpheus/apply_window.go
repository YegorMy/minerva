package morpheus

// RFC-014 P2.3a: the apply step of the Executor. A mapped (or valid empty) window is laid out in
// units from its stored mapping body; every unit goes record intent -> claim -> guarded apply ->
// fenced outcome, strictly through storage.ApplyStore. It never calls the Generator, never
// recaptures and never rebuilds an existing intent: a unit that already has an ApplyID is only
// claimed and replayed (a committed unit is verified, not skipped).

import (
	"context"
	"errors"
	"fmt"

	"github.com/YegorMy/minerva/extraction"
	"github.com/YegorMy/minerva/model"
)

// ApplyDisposition says what ApplyWindow did.
type ApplyDisposition string

const (
	ApplyDone          ApplyDisposition = "done"           // every unit committed and verified, the window is Complete
	ApplyBusy          ApplyDisposition = "busy"           // another live holder or a lost fence; nothing written by this call
	ApplyHeld          ApplyDisposition = "held"           // storage refused (policy, group outcome, incomplete installation)
	ApplyStale         ApplyDisposition = "stale"          // the guard failed: the unit stays stale, the window incomplete, no retry
	ApplyHole          ApplyDisposition = "hole"           // not applicable or unreadable: all_rejected, unmapped, denied, deleted, apply_partial
	ApplyCommitUnknown ApplyDisposition = "commit_unknown" // the reply of ApplyGuarded was lost twice; a later run verifies by replay
)

// ApplyResult is the result of ApplyWindow.
type ApplyResult struct {
	Disposition ApplyDisposition
	Reason      model.ReasonCode
	Install     model.WindowInstall
	ApplyIDs    []string
}

func hole(reason model.ReasonCode, ids []string) (ApplyResult, error) {
	return ApplyResult{Disposition: ApplyHole, Reason: reason, ApplyIDs: ids}, nil
}

// ApplyWindow applies the mapped window we of job jobID unit by unit and stops at the first unit
// that is not committed. 0 Generate, 0 recapture.
func (e *Executor) ApplyWindow(ctx context.Context, jobID string, we model.WorkEpoch) (ApplyResult, error) {
	if e.cfg.Apply == nil {
		return ApplyResult{Disposition: ApplyHole, Reason: model.ReasonUnsupportedMode}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	if err := we.Validate(); err != nil {
		return ApplyResult{}, err
	}
	if !e.claimWork(we.WorkKey) {
		return ApplyResult{Disposition: ApplyBusy}, nil
	}
	defer e.releaseWork(we.WorkKey)

	// the job must exist, be the caller's and own this window, also when resuming
	if err := e.cfg.Apply.VerifyApplyJob(ctx, e.auth, jobID, we); err != nil {
		if d, r, ok := classify(err); ok {
			return ApplyResult{Disposition: d, Reason: r}, nil
		}
		return ApplyResult{}, err
	}
	inst, err := e.cfg.Apply.LoadWindowInstall(ctx, e.auth, we)
	if err != nil {
		return ApplyResult{}, err
	}

	// Persisted intents are driven first: capture and mapping are needed only for a unit that
	// has no ApplyID yet, never to replay one that has.
	var layout []model.ApplyUnit
	var outcome model.WindowOutcome
	loaded := false
	var loadErr error
	load := func() (ApplyResult, bool) {
		if loaded {
			return ApplyResult{}, true
		}
		o, us, res, err := e.layoutOf(ctx, we)
		if err != nil {
			loadErr = err
			return ApplyResult{}, false
		}
		if res.Disposition != "" {
			return res, false
		}
		outcome, layout, loaded = o, us, true
		return ApplyResult{}, true
	}
	n := len(inst.Units)
	if n == 0 {
		if res, ok := load(); !ok {
			return res, loadErr
		}
		n = len(layout)
	}
	var ids []string
	for ix := 0; ix < n; ix++ {
		applyID := ""
		if ix < len(inst.Units) {
			applyID = inst.Units[ix].ApplyID
		}
		if applyID == "" {
			if res, ok := load(); !ok {
				res.ApplyIDs = ids
				return res, loadErr
			}
			if len(layout) != n {
				return hole(model.ReasonRequestConflict, ids)
			}
			rec, res, ok := e.recordIntent(ctx, jobID, we, outcome, layout[ix])
			if !ok {
				res.ApplyIDs = ids
				return res, nil
			}
			applyID = rec
		}
		ids = append(ids, applyID)
		if res, done := e.driveUnit(ctx, applyID); !done {
			res.ApplyIDs = ids
			return res, nil
		}
	}
	inst, err = e.cfg.Apply.LoadWindowInstall(ctx, e.auth, we)
	if err != nil {
		return ApplyResult{}, err
	}
	if !inst.Complete {
		return ApplyResult{Disposition: ApplyHeld, Reason: model.ReasonHeldInstallationIncomplete, Install: inst, ApplyIDs: ids}, nil
	}
	return ApplyResult{Disposition: ApplyDone, Install: inst, ApplyIDs: ids}, nil
}

// layoutOf reads the selected outcome and lays out the units of its stored mapping. ok=false
// carries the hole to return.
func (e *Executor) layoutOf(ctx context.Context, we model.WorkEpoch) (model.WindowOutcome, []model.ApplyUnit, ApplyResult, error) {
	var zero model.WindowOutcome
	holeOf := func(r model.ReasonCode) (model.WindowOutcome, []model.ApplyUnit, ApplyResult, error) {
		return zero, nil, ApplyResult{Disposition: ApplyHole, Reason: r}, nil
	}
	o, err := e.st.LoadOutcome(ctx, e.auth, we)
	if err != nil {
		return zero, nil, ApplyResult{}, err
	}
	switch o.Class {
	case model.OutcomeEmpty, model.OutcomeMapped, model.OutcomePartial, model.OutcomeStale:
	case model.OutcomeAllRejected:
		return holeOf(model.ReasonAllItemsRejected)
	case model.OutcomeDenied, model.OutcomeUnavailable:
		return holeOf(o.Reason)
	default:
		return holeOf(model.ReasonUnsupportedMode) // nothing mapped yet: not an apply candidate
	}
	if o.Mapping == nil {
		return holeOf(model.ReasonUnsupportedMode)
	}
	raw, err := e.st.ReadArtifact(ctx, e.auth, o.Mapping.BodySHA256, model.EpochRoot(we))
	if err != nil {
		if r, ok := holeReason(err); ok {
			return holeOf(r)
		}
		return zero, nil, ApplyResult{}, err
	}
	body, err := model.DecodeMappingBody(raw)
	if err != nil {
		return holeOf(model.ReasonRequestConflict)
	}
	us, err := model.LayoutUnits(we, o.OutputSHA256, body)
	if err != nil {
		return holeOf(model.ReasonRequestConflict)
	}
	return o, us, ApplyResult{}, nil
}

// holeReason maps an unreadable-source error to the reason of a hole.
func holeReason(err error) (model.ReasonCode, bool) {
	switch {
	case errors.Is(err, model.ErrDenied):
		return model.ReasonGuardSourceDenied, true
	case errors.Is(err, model.ErrDeleted):
		return model.ReasonSourceTombstoned, true
	}
	return "", false
}

// classify maps a storage error of the apply path to a disposition. ok=false means the outcome
// is unknown (an infrastructure error or a lost reply).
func classify(err error) (ApplyDisposition, model.ReasonCode, bool) {
	r := model.ReasonOf(err)
	switch {
	case errors.Is(err, model.ErrStale):
		if r == model.ReasonApplyFenceLost {
			return ApplyBusy, r, true
		}
		return ApplyStale, r, true
	case errors.Is(err, model.ErrConflict):
		switch r {
		case "":
			return ApplyBusy, "", true // a live claim of someone else
		case model.ReasonApplyPartial:
			return ApplyHole, r, true
		}
		return ApplyHeld, r, true
	case errors.Is(err, model.ErrDenied), errors.Is(err, model.ErrDeleted):
		hr, _ := holeReason(err)
		return ApplyHole, hr, true
	case errors.Is(err, model.ErrInvalid), errors.Is(err, model.ErrNotFound):
		return ApplyHole, r, true
	}
	return "", "", false
}

// recordIntent builds the intent of a unit from the frozen capture and records it.
func (e *Executor) recordIntent(ctx context.Context, jobID string, we model.WorkEpoch, o model.WindowOutcome, u model.ApplyUnit) (string, ApplyResult, bool) {
	fail := func(err error) (string, ApplyResult, bool) {
		if d, r, ok := classify(err); ok {
			return "", ApplyResult{Disposition: d, Reason: r}, false
		}
		return "", ApplyResult{Disposition: ApplyCommitUnknown, Reason: model.ReasonCommitUnknown}, false
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	if err != nil && !errors.Is(err, model.ErrDeleted) {
		return fail(err)
	}
	if errors.Is(err, model.ErrDeleted) {
		return "", ApplyResult{Disposition: ApplyHole, Reason: model.ReasonSourceTombstoned}, false
	}
	wd, err := e.st.LoadWork(ctx, e.auth, we.WorkKey)
	if err != nil {
		return fail(err)
	}
	var seq int64 = 1
	for _, ep := range wd.Epochs {
		if ep.Epoch == we.Epoch && ep.ClaimSeq > seq {
			seq = ep.ClaimSeq
		}
	}
	w := wd.Work
	outputs := []model.PlanOutput{{WorkKey: we.WorkKey, Epoch: we.Epoch, OutputSHA256: o.OutputSHA256}}
	sources := []model.PlanSource{{ConversationID: w.ConversationID, SourceDigest: cp.Guard.SourceDigest}}
	kind := model.PlanItem
	switch {
	case len(u.Members) == 0:
		kind = model.PlanReplacement
	case len(u.Members) > 1:
		kind = model.PlanGroup
	}
	plan, err := extraction.NewApplyPlan(kind, w.SpaceID, e.auth.Principal, w.ConfigID, outputs, u.Members, nil, sources, 0)
	if err != nil {
		return fail(fmt.Errorf("morpheus: apply plan: %w", err))
	}
	guard := model.ApplyGuard{Parts: []model.JobGuard{cp.Guard}, Set: model.SetGuard{SpaceID: w.SpaceID, Principal: e.auth.Principal, ConfigID: w.ConfigID, SetID: plan.SetID,
		Sources: []model.SourceConfirm{{ConversationID: w.ConversationID, SourceDigest: cp.Guard.SourceDigest, Status: model.ReadOK}}}}
	rec, err := e.cfg.Apply.RecordApplyIntent(ctx, e.auth, model.ApplyIntent{JobID: jobID, Plan: plan, Guard: guard,
		WorkFences: []model.WorkFence{{WorkKey: we.WorkKey, Epoch: we.Epoch, ClaimSeq: seq}}})
	if err != nil {
		return fail(err)
	}
	return rec.ApplyID, ApplyResult{}, true
}

// driveUnit claims and applies one persisted intent. done=true means the unit is committed and
// verified; otherwise the result describes why the window stops here.
func (e *Executor) driveUnit(ctx context.Context, applyID string) (ApplyResult, bool) {
	st := e.cfg.Apply
	fence, err := st.ClaimApply(ctx, e.auth, applyID, e.cfg.Owner, e.cfg.LeaseTTL)
	if err != nil {
		if d, r, ok := classify(err); ok {
			return ApplyResult{Disposition: d, Reason: r}, false
		}
		return ApplyResult{Disposition: ApplyCommitUnknown, Reason: model.ReasonCommitUnknown}, false
	}
	var res model.GuardedApplyResult
	for attempt := 0; ; attempt++ {
		res, err = st.ApplyGuarded(ctx, e.auth, applyID, fence)
		if err == nil {
			break
		}
		d, r, known := classify(err)
		if known {
			cc, cancel := e.cleanupCtx(ctx)
			switch d {
			case ApplyStale:
				_ = st.RecordApplyOutcome(cc, e.auth, fence, model.ApplyOutcome{State: model.ApplyStaleState, Reason: r})
			case ApplyHeld:
				_ = st.RecordApplyOutcome(cc, e.auth, fence, model.ApplyOutcome{State: model.ApplyRejected, Reason: r})
			}
			cancel()
			return ApplyResult{Disposition: d, Reason: r}, false
		}
		// unknown: the commit may have happened. Say so (a no-op if it did) and retry the same ApplyID once.
		cc, cancel := e.cleanupCtx(ctx)
		_ = st.RecordApplyOutcome(cc, e.auth, fence, model.ApplyOutcome{State: model.ApplyCommitUnknown, Reason: model.ReasonCommitUnknown})
		cancel()
		if attempt >= 1 {
			return ApplyResult{Disposition: ApplyCommitUnknown, Reason: model.ReasonCommitUnknown}, false
		}
	}
	// the marker exists: verify it under the fence, never write it
	if err := st.RecordApplyOutcome(ctx, e.auth, fence, model.ApplyOutcome{State: model.ApplyCommitted, Outcome: res.Outcome}); err != nil {
		if d, r, ok := classify(err); ok {
			return ApplyResult{Disposition: d, Reason: r}, false
		}
		return ApplyResult{Disposition: ApplyHole, Reason: model.ReasonApplyPartial}, false
	}
	return ApplyResult{}, true
}
