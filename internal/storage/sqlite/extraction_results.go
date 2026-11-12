package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/policy"
	"aluna/minerva/runner"
	"aluna/minerva/storage"
)

// resultDigest identifies one reported result of an attempt (for idempotency and conflicts).
func resultDigest(r model.AttemptResult) string {
	return digestJSON(struct {
		Status, ErrorCode, OutputSHA string
		Usage                        runner.Usage
		Cost                         *int64
	}{r.Status, r.ErrorCode, r.OutputSHA, r.Usage, r.Cost})
}

func validateResult(res model.AttemptResult, payload []byte) error {
	if res.AttemptID == "" || (res.Cost != nil && *res.Cost < 0) {
		return model.ErrInvalid
	}
	switch res.Status {
	case "ok":
		if len(payload) == 0 || !isHex64(res.OutputSHA) || shaHex(payload) != res.OutputSHA {
			return model.ErrInvalid
		}
	case "failed", "cancelled", "unknown":
		if len(payload) != 0 || res.OutputSHA != "" {
			return model.ErrInvalid
		}
	default:
		return model.ErrInvalid
	}
	return nil
}

// FinishAttempt is the accounting-only form: an ok result needs a body and goes through
// AcceptAttemptResult.
func (s *Store) FinishAttempt(ctx context.Context, auth model.Auth, res model.AttemptResult, fence model.ClaimToken) error {
	if res.Status == "ok" {
		return model.ErrInvalid
	}
	_, err := s.AcceptAttemptResult(ctx, auth, res, nil, fence)
	return err
}

// AcceptAttemptResult is the durable "result accepted" step. In ONE transaction it checks the
// fence, stores the body content-addressed with its root links (ok only), settles the attempt
// and the ledger exactly once. A stale fence never returns early: the spend is accounted, the
// result is not published and gives no selection right. Selection never happens here.
func (s *Store) AcceptAttemptResult(ctx context.Context, auth model.Auth, res model.AttemptResult, payload []byte, fence model.ClaimToken) (storage.AcceptOutcome, error) {
	if err := validateResult(res, payload); err != nil {
		return storage.AcceptOutcome{}, err
	}
	rd := resultDigest(res)
	var out storage.AcceptOutcome
	err := s.txn(ctx, "accept", func(c querier) error {
		att, err := loadAttempt(ctx, c, res.AttemptID)
		if err != nil {
			return err
		}
		job, err := loadJob(ctx, c, att.JobID)
		if err != nil {
			return err
		}
		if job.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, job.Space, true, att.ID); err != nil {
			return err
		}
		lg, err := loadLedger(ctx, c, job.LedgerID)
		if err != nil {
			return reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
		}
		now := time.Now()
		if att.Status != "intent" && att.Status != "queued" {
			if att.ResultSHA != "" { // a result of the executor was already stored
				if att.ResultSHA != rd {
					return reasoned(model.ErrConflict, model.ReasonRequestConflict)
				}
				out = storage.AcceptOutcome{Accepted: att.Accepted, Disposition: model.ReasonCode(att.Disposition), Replayed: true}
				if out.Disposition != model.ReasonLateUnselected && out.Disposition != model.ReasonDiscardedDup && out.Disposition != model.ReasonSourceTombstoned && out.Disposition != model.ReasonGuardSourceDenied {
					out.Disposition = ""
				}
				return nil
			}
			// the attempt was recovered to unknown without a result: this is late usage
			if att.LateResultSHA != "" {
				if att.LateResultSHA != rd {
					return reasoned(model.ErrConflict, model.ReasonRequestConflict)
				}
				out = storage.AcceptOutcome{Disposition: model.ReasonLateUnselected, Replayed: true}
				return nil
			}
			return s.acceptLate(ctx, c, job, lg, att, res, rd, &out)
		}
		ep, err := loadEpoch(ctx, c, att.WorkKey, att.Epoch)
		if err != nil {
			return err
		}
		work, err := loadWork(ctx, c, att.WorkKey)
		if err != nil {
			return err
		}
		current := fence == model.ClaimToken(att.ClaimSeq) && ep.ClaimSeq == att.ClaimSeq && ep.ClaimAttempt == att.ID && att.Epoch == work.CurrentEpoch
		disposition := model.ReasonCode("")
		accepted := false
		switch {
		case !current:
			disposition = model.ReasonLateUnselected
		case ep.SelectedAttempt != "":
			disposition = model.ReasonDiscardedDup
		case res.Status == "ok":
			live, err := s.depsLive(ctx, c, auth, work.Space, ep.GuardJSON)
			if errors.Is(err, model.ErrDenied) {
				// The attempt was legitimately claimed and its spend is real: account it, publish nothing.
				disposition = model.ReasonGuardSourceDenied
				break
			}
			if err != nil {
				return err
			}
			if !live {
				disposition = model.ReasonSourceTombstoned
				break
			}
			deps, _ := guardClosure(ep.GuardJSON)
			blob := model.ArtifactBlob{SHA256: res.OutputSHA, SpaceID: work.Space, Principal: work.Principal, Kind: artifactOutput, Body: payload}
			for _, d := range deps {
				blob.SourceDeps = append(blob.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: d})
			}
			// The whole publication (body + both root links) is atomic: a policy refusal at any
			// source check rolls it back, while the accounting below stays in this transaction.
			if _, err := c.ExecContext(ctx, "SAVEPOINT publish_output"); err != nil {
				return err
			}
			var perr error
			for _, root := range []model.ArtifactRoot{model.EpochRoot(model.WorkEpoch{WorkKey: att.WorkKey, Epoch: att.Epoch}), {Kind: "attempt", ID: att.ID}} {
				if perr = s.putArtifactTx(ctx, c, auth, blob, root); perr != nil {
					break
				}
			}
			if perr != nil {
				if _, err := c.ExecContext(ctx, "ROLLBACK TO SAVEPOINT publish_output"); err != nil {
					return err
				}
			}
			if _, err := c.ExecContext(ctx, "RELEASE SAVEPOINT publish_output"); err != nil {
				return err
			}
			if errors.Is(perr, model.ErrDenied) {
				disposition = model.ReasonGuardSourceDenied
				break
			}
			if perr != nil {
				return perr
			}
			accepted = true
		default:
			accepted = true // failed / cancelled / unknown of the current claim holder
		}
		usage, _ := json.Marshal(res.Usage)
		acc := 0
		if accepted && res.Status == "ok" {
			acc = 1
		}
		var outSHA any
		if res.Status == "ok" {
			outSHA = res.OutputSHA
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET status=?,error_code=?,output_sha=?,accepted=?,disposition=?,usage_json=?,result_sha=?,finished_at=? WHERE id=? AND status IN ('intent','queued')",
			res.Status, res.ErrorCode, outSHA, acc, string(disposition), string(usage), rd, ts(now), att.ID); err != nil {
			return err
		}
		if err := settleFresh(ctx, c, job, lg, att, res); err != nil {
			return err
		}
		if current && att.Epoch == work.CurrentEpoch {
			state := model.WorkClaimed
			switch res.Status {
			case "failed":
				state = model.WorkFailed
			case "cancelled":
				state = model.WorkCancelled
			case "unknown":
				state = model.WorkUnknown
			}
			if _, err := c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason=? WHERE work_key=?", string(state), string(disposition), att.WorkKey); err != nil {
				return err
			}
			epState := "open"
			if acc == 1 {
				epState = "accepted"
			}
			if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET state=? WHERE work_key=? AND epoch=? AND selected_attempt_id IS NULL", epState, att.WorkKey, att.Epoch); err != nil {
				return err
			}
		}
		out = storage.AcceptOutcome{Accepted: acc == 1, Disposition: disposition}
		return nil
	})
	return out, err
}

// depsLive reports whether every guard source event still exists and is not deleted; a denied
// read is an error (the caller may not hold derived data of that source).
func (s *Store) depsLive(ctx context.Context, c querier, auth model.Auth, space, guardJSON string) (bool, error) {
	ids, err := guardClosure(guardJSON)
	if err != nil {
		return false, err
	}
	live := true
	for _, id := range ids {
		if err := s.authorize(ctx, auth, space, policy.SourceRead, id); err != nil {
			return false, err
		}
		st, err := srcEventState(ctx, c, id)
		if errors.Is(err, model.ErrNotFound) {
			live = false
			continue
		}
		if err != nil {
			return false, err
		}
		if st.Deleted || st.Space != space {
			live = false
		}
	}
	return live, nil
}

// acceptLate records the result of an executor whose attempt was already recovered to unknown.
// Measured usage is accounted once (never twice, never after an operator decision) but the
// unknown reserve is released only by ReconcileLedger.
func (s *Store) acceptLate(ctx context.Context, c querier, job jobRow, lg ledgerRow, att attemptRow, res model.AttemptResult, rd string, out *storage.AcceptOutcome) error {
	var decided int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_ledger WHERE ledger_id=? AND attempt_id=? AND kind='reconcile' AND decision IN ('known_cost','no_call')", lg.ID, att.ID).Scan(&decided); err != nil {
		return err
	}
	if decided == 0 && res.Cost != nil {
		if _, err := insertLedger(ctx, c, ledgerInsert{LedgerID: lg.ID, JobID: job.ID, AttemptID: att.ID, Kind: model.LedgerSettle, OperationID: "late",
			DMetered: *res.Cost, Usage: res.Usage, PriceTable: job.PriceTable}); err != nil {
			return err
		}
	}
	usage, _ := json.Marshal(res.Usage)
	if _, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET late_result_sha=?,usage_json=?,disposition=? WHERE id=?", rd, string(usage), string(model.ReasonLateUnselected), att.ID); err != nil {
		return err
	}
	*out = storage.AcceptOutcome{Disposition: model.ReasonLateUnselected}
	return nil
}

// SelectOutput selects at most one output per (WorkKey, Epoch) by CAS on the claim token.
func (s *Store) SelectOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch, attemptID, outputSHA string, fence model.ClaimToken) (bool, error) {
	if err := we.Validate(); err != nil {
		return false, err
	}
	if attemptID == "" || !isHex64(outputSHA) {
		return false, model.ErrInvalid
	}
	selected := false
	err := s.txn(ctx, "select", func(c querier) error {
		work, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, true, we.WorkKey); err != nil {
			return err
		}
		ep, err := loadEpoch(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		att, err := loadAttempt(ctx, c, attemptID)
		if err != nil || att.WorkKey != we.WorkKey || att.Epoch != we.Epoch {
			return model.ErrInvalid
		}
		if ep.SelectedAttempt != "" && ep.SelectedAttempt != attemptID {
			if att.Status == "ok" && att.Accepted {
				_, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET disposition=? WHERE id=?", string(model.ReasonDiscardedDup), attemptID)
				return err // selected stays false; the spend of the attempt is untouched
			}
			return model.ErrInvalid
		}
		if we.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		if ep.ClaimSeq != int64(fence) || ep.ClaimAttempt != attemptID {
			return stale(model.ReasonFenceLost)
		}
		if att.Status != "ok" || !att.Accepted || att.OutputSHA != outputSHA {
			return model.ErrInvalid
		}
		depsSHA, err := guardDepsSHA(ep.GuardJSON)
		if err != nil {
			return err
		}
		var state string
		var hasBody int
		err = c.QueryRowContext(ctx, "SELECT state,body IS NOT NULL FROM extraction_artifacts WHERE sha256=? AND space_id=? AND principal=? AND source_deps_sha=?", outputSHA, work.Space, work.Principal, depsSHA).Scan(&state, &hasBody)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if state != "live" || hasBody == 0 {
			return model.ErrDeleted
		}
		var linked int
		root := model.EpochRoot(we)
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_artifact_roots WHERE sha256=? AND space_id=? AND principal=? AND source_deps_sha=? AND root_kind=? AND root_id=?", outputSHA, work.Space, work.Principal, depsSHA, root.Kind, root.ID).Scan(&linked); err != nil {
			return err
		}
		if linked == 0 {
			return model.ErrNotFound
		}
		if ep.SelectedAttempt == attemptID {
			if ep.SelectedSHA != outputSHA {
				return model.ErrInvalid
			}
			selected = true
			return nil
		}
		holder, err := loadJob(ctx, c, ep.ClaimJob)
		if err != nil {
			return err
		}
		if !holder.live(time.Now()) {
			return stale(model.ReasonLeaseLost)
		}
		res, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET selected_attempt_id=?,selected_output_sha=?,state='selected' WHERE work_key=? AND epoch=? AND selected_attempt_id IS NULL AND claim_seq=?",
			attemptID, outputSHA, we.WorkKey, we.Epoch, int64(fence))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return stale(model.ReasonFenceLost)
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason='' WHERE work_key=?", string(model.WorkSelected), we.WorkKey); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_tasks SET outcome='ran' WHERE job_id=? AND work_key=?", att.JobID, we.WorkKey); err != nil {
			return err
		}
		selected = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return selected, nil
}

// acceptedLive reports whether the accepted attempt's output copy (identified by its sha and the
// epoch guard's dependency digest) is still live with a body.
func acceptedLive(ctx context.Context, c querier, work workRow, ep epochRow, acc *attemptRow) (bool, error) {
	depsSHA, err := guardDepsSHA(ep.GuardJSON)
	if err != nil {
		return false, err
	}
	var n int
	err = c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_artifacts WHERE sha256=? AND space_id=? AND principal=? AND source_deps_sha=? AND state='live' AND body IS NOT NULL", acc.OutputSHA, work.Space, work.Principal, depsSHA).Scan(&n)
	return n > 0, err
}

// ReclaimAccepted CAS-reclaims processing of an already accepted, unselected result once the
// previous claim holder's lease has expired. It grants the right to SelectOutput only: no
// provider attempt, no reserve, no new epoch and no new guard.
func (s *Store) ReclaimAccepted(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch) (model.ClaimToken, error) {
	return s.reclaimAccepted(ctx, auth, jobID, we, nil)
}

func (s *Store) reclaimAccepted(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch, fence *model.ProcessingFence) (model.ClaimToken, error) {
	if err := we.Validate(); err != nil {
		return 0, err
	}
	var token model.ClaimToken
	err := s.txn(ctx, "reclaim", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		if fence != nil {
			if err := checkFence(job, *fence); err != nil {
				return err
			}
		}
		member, err := taskExists(ctx, c, job.ID, we.WorkKey)
		if err != nil {
			return err
		}
		if !member {
			return model.ErrDenied
		}
		now := time.Now()
		if !job.live(now) {
			return reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		work, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if we.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt != "" {
			return reasoned(model.ErrConflict, model.ReasonReuseCompleted)
		}
		atts, err := attemptsOf(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		var acc *attemptRow
		for i := range atts {
			if atts[i].Status == "ok" && atts[i].Accepted {
				acc = &atts[i]
				break
			}
		}
		if acc == nil {
			return model.ErrConflict // nothing accepted: a new provider attempt is not a reclaim
		}
		live, err := acceptedLive(ctx, c, work, ep, acc)
		if err != nil {
			return err
		}
		if !live {
			return model.ErrDeleted
		}
		if ep.ClaimJob == job.ID && ep.ClaimAttempt == acc.ID {
			token = model.ClaimToken(ep.ClaimSeq) // already ours: idempotent
			return nil
		}
		if err := releaseOrHold(ctx, c, ep, now, job.ID); err != nil {
			return err
		}
		if ep.ClaimJob != "" && ep.ClaimJob != job.ID {
			holder, err := loadJob(ctx, c, ep.ClaimJob)
			if err != nil {
				return err
			}
			if holder.live(now) {
				return reasoned(model.ErrConflict, model.ReasonClaimHeld)
			}
		}
		seq := ep.ClaimSeq + 1
		if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET claim_seq=?,claim_job_id=?,claim_attempt_id=? WHERE work_key=? AND epoch=? AND claim_seq=?", seq, job.ID, acc.ID, we.WorkKey, we.Epoch, ep.ClaimSeq); err != nil {
			return err
		}
		token = model.ClaimToken(seq)
		return nil
	})
	return token, err
}

// ReleaseAccepted is the holder's explicit, checkable release of its processing claim on an
// accepted, unselected result (for a retry after a schema or guard failure). It requires the live
// holder job and the current fence; the accepted result stops counting as accepted, the fence is
// bumped and the claim cleared, so a retry or new epoch may follow. Anything else is refused.
func (s *Store) ReleaseAccepted(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch, fence model.ClaimToken) error {
	if err := we.Validate(); err != nil {
		return err
	}
	return s.txn(ctx, "release_accepted", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		if !job.live(time.Now()) {
			return reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		work, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if we.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt != "" {
			return reasoned(model.ErrConflict, model.ReasonReuseCompleted)
		}
		if ep.ClaimJob != job.ID || ep.ClaimSeq != int64(fence) {
			return stale(model.ReasonFenceLost)
		}
		res, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET accepted=0,disposition=? WHERE work_key=? AND epoch=? AND status='ok' AND accepted=1", string(model.ReasonClaimReleased), we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.ErrConflict // nothing accepted to release
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_epochs SET claim_seq=claim_seq+1,claim_job_id=NULL,claim_attempt_id=NULL,state='open' WHERE work_key=? AND epoch=? AND claim_seq=?", we.WorkKey, we.Epoch, ep.ClaimSeq)
		return err
	})
}

// retryReasons are the stale/guard reasons that may start an explicit retry epoch.
var retryReasons = map[model.ReasonCode]bool{
	model.ReasonGuardSourceChanged: true, model.ReasonGuardSourceDenied: true, model.ReasonGuardPathChanged: true,
	model.ReasonGuardCorrectionNew: true, model.ReasonGuardTargetMoved: true, model.ReasonGuardQuarantined: true,
	model.ReasonGuardAuthRevoked: true, model.ReasonGuardSetChanged: true,
}

// NewEpoch starts a new epoch explicitly (retry-stale). Seeding and reactivation belong to P2.3
// and fail closed here without any mutation.
func (s *Store) NewEpoch(ctx context.Context, auth model.Auth, workKey string, reason model.ReasonCode, seedOutputSHA string) (model.WorkEpoch, error) {
	var out model.WorkEpoch
	err := s.txn(ctx, "new_epoch", func(c querier) error {
		work, err := loadWork(ctx, c, workKey)
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, true, workKey); err != nil {
			return err
		}
		if seedOutputSHA != "" || reason == model.ReasonReactivated {
			return reasoned(model.ErrConflict, model.ReasonHeldReactivationUnproven)
		}
		if !retryReasons[reason] {
			return model.ErrInvalid
		}
		ep, err := loadEpoch(ctx, c, workKey, work.CurrentEpoch)
		if err != nil {
			return err
		}
		if err := releaseOrHold(ctx, c, ep, time.Now(), ""); err != nil {
			return err
		}
		next := work.CurrentEpoch + 1
		if _, err := c.ExecContext(ctx, "INSERT INTO extraction_epochs(work_key,epoch,state,reason) VALUES(?,?,'pending',?)", workKey, next, string(reason)); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET state='superseded' WHERE work_key=? AND epoch=? AND selected_attempt_id IS NULL", workKey, work.CurrentEpoch); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_work SET current_epoch=?,state=?,reason=? WHERE work_key=?", next, string(model.WorkPending), string(reason), workKey); err != nil {
			return err
		}
		out = model.WorkEpoch{WorkKey: workKey, Epoch: next}
		return nil
	})
	return out, err
}

func (s *Store) LoadSelectedOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.SelectedOutput, error) {
	if err := we.Validate(); err != nil {
		return model.SelectedOutput{}, err
	}
	var attemptID, sha string
	err := s.snapshot(ctx, func(c querier) error {
		w, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if w.Principal != auth.Principal {
			return model.ErrDenied
		}
		ep, err := loadEpoch(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt == "" {
			return model.ErrNotFound
		}
		attemptID, sha = ep.SelectedAttempt, ep.SelectedSHA
		return nil
	})
	if err != nil {
		return model.SelectedOutput{}, err
	}
	body, err := s.ReadArtifact(ctx, auth, sha, model.EpochRoot(we))
	if err != nil {
		return model.SelectedOutput{}, err
	}
	out := model.SelectedOutput{WorkEpoch: we, AttemptID: attemptID, OutputSHA256: sha, Bytes: body}
	if err := out.Verify(); err != nil {
		return model.SelectedOutput{}, err
	}
	return out, nil
}
