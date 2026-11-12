package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"aluna/minerva/internal/app"
	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.JobsStore = (*Store)(nil)

// validateBudget applies the P2.1 cap conventions (decisions note, section 1 and the Sol
// refinement): nil = not limited, zero/negative = budget_invalid, MaxCallsPerWork is mandatory
// and positive, metered requires a USD cap, subscription requires a call cap, and a cap the mode
// cannot enforce is rejected, never ignored.
func validateBudget(b model.BudgetLimits) error {
	if b.Validate() != nil {
		return reasoned(model.ErrInvalid, model.ReasonBudgetInvalid)
	}
	return nil
}

func (s *Store) CreateJob(ctx context.Context, auth model.Auth, spec model.JobSpec) (model.JobRecord, error) {
	if err := validateBudget(spec.Budget); err != nil {
		return model.JobRecord{}, err
	}
	if err := spec.Validate(); err != nil {
		return model.JobRecord{}, err
	}
	if spec.Principal != auth.Principal {
		return model.JobRecord{}, model.ErrDenied
	}
	if err := s.authorizeSpace(ctx, auth, spec.SpaceID, true, spec.LedgerID); err != nil {
		return model.JobRecord{}, err
	}
	scope := sortedUnique(spec.Scope)
	spec.Scope = scope
	cfg, _ := json.Marshal(spec.Config)
	scopeJSON, _ := json.Marshal(scope)
	budget, _ := json.Marshal(spec.Budget)
	rec := model.JobRecord{ID: app.NewID("xjob"), JobSpec: spec, State: "created", CreatedAt: time.Now().UTC()}
	err := s.txn(ctx, "create_job", func(c querier) error {
		lg, err := loadLedger(ctx, c, spec.LedgerID)
		switch {
		case errors.Is(err, model.ErrNotFound):
			b := spec.Budget
			if _, err := c.ExecContext(ctx, `INSERT INTO extraction_ledgers(ledger_id,principal,space_id,mode,max_calls,max_metered_pico,max_unknown_attempts,max_calls_per_work,price_table_id)
 VALUES(?,?,?,?,?,?,?,?,?)`, spec.LedgerID, spec.Principal, spec.SpaceID, b.Mode, capArg(b.MaxCalls), capArg(b.MaxMeteredPico), capArg(b.MaxUnknownAttempts), b.MaxCallsPerWork, spec.PriceTableID); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if lg.Principal != spec.Principal || lg.Space != spec.SpaceID {
				return model.ErrDenied
			}
			if !lg.Limits.Equal(spec.Budget) || lg.PriceTable != spec.PriceTableID {
				return reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
			}
		}
		apply := 0
		if spec.ApplyEnabled {
			apply = 1
		}
		_, err = c.ExecContext(ctx, `INSERT INTO extraction_jobs(id,space_id,principal,config_id,config_json,scope_json,ledger_id,price_table_id,budget_json,apply_enabled,state,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, rec.ID, spec.SpaceID, spec.Principal, spec.ConfigID, string(cfg), string(scopeJSON), spec.LedgerID, spec.PriceTableID, string(budget), apply, rec.State, ts(rec.CreatedAt))
		return err
	})
	if err != nil {
		return model.JobRecord{}, err
	}
	return rec, nil
}

// AcquireLease is a CAS on the job only. Taking a lease whose previous term expired first turns
// the job's dangling attempts into explicit unknowns (the expiry is the proof of lost ownership).
func (s *Store) AcquireLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) error {
	_, err := s.acquireLease(ctx, auth, jobID, owner, ttl, false)
	return err
}

// acquireLease takes a free or expired lease with a new term (lease_term+1). A live lease of the
// same owner is renewed by the legacy form (same term); the processing form never renews.
func (s *Store) acquireLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration, processing bool) (model.ProcessingFence, error) {
	if owner == "" || ttl <= 0 {
		return model.ProcessingFence{}, model.ErrInvalid
	}
	var fence model.ProcessingFence
	err := s.txn(ctx, "lease", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		now := time.Now()
		term := job.LeaseTerm
		if job.LeaseOwner != "" {
			if job.live(now) {
				if processing || job.LeaseOwner != owner {
					return reasoned(model.ErrConflict, model.ReasonLeaseLost)
				}
			} else {
				if err := recoverJob(ctx, c, job.ID, now); err != nil {
					return err
				}
				// A new ownership term: every dispatch fence granted to the previous term (including the
				// right to select an accepted result) is invalidated; the new term must ReclaimAccepted.
				// Queued asynchronous dispatch claims remain valid until their original result settles.
				if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET claim_seq=claim_seq+1 WHERE claim_job_id=? AND selected_attempt_id IS NULL AND NOT EXISTS(SELECT 1 FROM extraction_attempts a WHERE a.id=extraction_epochs.claim_attempt_id AND a.status='queued')", job.ID); err != nil {
					return err
				}
				term++
			}
		} else {
			term++
		}
		fence = model.ProcessingFence{JobID: jobID, Owner: owner, LeaseTerm: term}
		_, err = c.ExecContext(ctx, "UPDATE extraction_jobs SET lease_owner=?,lease_expires_at=?,state='leased',lease_term=? WHERE id=?", owner, ts(now.Add(ttl)), term, jobID)
		return err
	})
	if err != nil {
		return model.ProcessingFence{}, err
	}
	return fence, nil
}

func recoverJob(ctx context.Context, c querier, jobID string, now time.Time) error {
	rows, err := c.QueryContext(ctx, "SELECT "+attemptCols+" FROM extraction_attempts WHERE job_id=? AND status='intent'", jobID)
	if err != nil {
		return err
	}
	var atts []attemptRow
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			rows.Close()
			return err
		}
		atts = append(atts, a)
	}
	rows.Close()
	for _, a := range atts {
		if err := markUnknown(ctx, c, a, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) EnsureWork(ctx context.Context, auth model.Auth, jobID string, w model.WorkSpec) (model.WorkRecord, bool, error) {
	if err := w.Validate(); err != nil {
		return model.WorkRecord{}, false, err
	}
	var rec model.WorkRecord
	reused := false
	err := s.txn(ctx, "ensure_work", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		if w.SpaceID != job.Space || w.Principal != job.Principal {
			return model.ErrDenied
		}
		if w.ConfigID != job.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		existing, err := loadWork(ctx, c, w.WorkKey)
		switch {
		case errors.Is(err, model.ErrNotFound):
			if _, err := c.ExecContext(ctx, `INSERT INTO extraction_work(work_key,space_id,principal,conversation_id,window_key,config_id,ordinal,current_epoch,state)
 VALUES(?,?,?,?,?,?,?,1,?)`, w.WorkKey, w.SpaceID, w.Principal, w.ConversationID, string(w.WindowKey), w.ConfigID, w.Ordinal, string(model.WorkPending)); err != nil {
				return err
			}
			if _, err := c.ExecContext(ctx, "INSERT INTO extraction_epochs(work_key,epoch,state) VALUES(?,1,'pending')", w.WorkKey); err != nil {
				return err
			}
			existing, err = loadWork(ctx, c, w.WorkKey)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if existing.Principal != job.Principal {
				return model.ErrDenied
			}
			reused = true
		}
		if _, err := c.ExecContext(ctx, "INSERT OR IGNORE INTO extraction_tasks(job_id,work_key,outcome) VALUES(?,?,'pending')", jobID, w.WorkKey); err != nil {
			return err
		}
		rec = existing.record()
		return nil
	})
	return rec, reused, err
}

func (s *Store) AdmitAndClaim(ctx context.Context, auth model.Auth, jobID string, req model.AdmitRequest) (model.Claim, error) {
	return s.admitAndClaim(ctx, auth, jobID, req, nil)
}

func (s *Store) admitAndClaim(ctx context.Context, auth model.Auth, jobID string, req model.AdmitRequest, fence *model.ProcessingFence) (model.Claim, error) {
	if err := req.WorkEpoch.Validate(); err != nil {
		return model.Claim{}, err
	}
	g := req.Guard
	if req.AttemptID == "" || req.Fingerprint == "" || g.WorkKey != req.WorkKey || g.Epoch != req.Epoch {
		return model.Claim{}, model.ErrInvalid
	}
	guardSHA := g.SHA256()
	guardJSON, _ := json.Marshal(g)
	var claim model.Claim
	err := s.txn(ctx, "admit", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, jobID, true)
		if err != nil {
			return err
		}
		if fence != nil {
			if err := checkFence(job, *fence); err != nil {
				return err
			}
		}
		if g.SpaceID != job.Space || g.Principal != job.Principal {
			return model.ErrDenied
		}
		work, err := loadWork(ctx, c, req.WorkKey)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return model.ErrDenied
			}
			return err
		}
		member, err := taskExists(ctx, c, job.ID, work.Key)
		if err != nil {
			return err
		}
		if work.Principal != job.Principal || work.Space != job.Space || !member {
			return model.ErrDenied
		}
		if work.ConfigID != job.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		// exact replay of an earlier admission
		if att, err := loadAttempt(ctx, c, req.AttemptID); err == nil {
			if att.JobID != job.ID || att.WorkKey != req.WorkKey || att.Epoch != req.Epoch || att.Fingerprint != req.Fingerprint ||
				att.ReservePico != req.ReservePicoUSD || att.GuardSHA != guardSHA {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			claim = model.Claim{Attempt: att.record(), Token: model.ClaimToken(att.ClaimSeq)}
			return nil
		} else if !errors.Is(err, model.ErrNotFound) {
			return err
		}
		now := time.Now()
		if !job.live(now) {
			return reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		if req.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, req.WorkKey, req.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt != "" {
			return reasoned(model.ErrConflict, model.ReasonReuseCompleted)
		}
		prior, err := attemptsOf(ctx, c, req.WorkKey, req.Epoch)
		if err != nil {
			return err
		}
		if len(prior) > 0 && prior[0].Fingerprint != req.Fingerprint {
			return reasoned(model.ErrConflict, model.ReasonFingerprintMismatch)
		}
		if ep.GuardSHA != "" && ep.GuardSHA != guardSHA {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // the guard is immutable per epoch
		}
		if err := releaseOrHold(ctx, c, ep, now, job.ID); err != nil {
			return err
		}
		if err := refuseLiveAccepted(ctx, c, work, ep, job.ID); err != nil {
			return err
		}
		lg, err := loadLedger(ctx, c, job.LedgerID)
		if err != nil {
			return reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
		}
		totals, err := sumTotals(ctx, c, lg.ID)
		if err != nil {
			return err
		}
		var callsOnWork int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_attempts WHERE work_key=?", req.WorkKey).Scan(&callsOnWork); err != nil {
			return err
		}
		if lg.Mode == model.BudgetMetered && req.ReservePicoUSD == 0 {
			return reasoned(model.ErrConflict, model.ReasonBudgetUnknown) // an unpriced reserve is not a free call
		}
		if r := lg.Limits.Admit(totals, callsOnWork, job.PriceTable != "", req.ReservePicoUSD); r != "" {
			return reasoned(model.ErrConflict, r)
		}
		seq := ep.ClaimSeq + 1
		n := callsOnWork + 1
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_attempts(id,job_id,work_key,epoch,n,runner_fingerprint,status,claim_seq,reserve_pico,guard_sha,started_at)
 VALUES(?,?,?,?,?,?,'intent',?,?,?,?)`, req.AttemptID, job.ID, req.WorkKey, req.Epoch, n, req.Fingerprint, seq, req.ReservePicoUSD, guardSHA, ts(now)); err != nil {
			return err
		}
		reserve := ledgerInsert{LedgerID: lg.ID, JobID: job.ID, AttemptID: req.AttemptID, Kind: model.LedgerReserve, DOpen: req.ReservePicoUSD, PriceTable: job.PriceTable}
		if lg.Mode == model.BudgetSubscription {
			reserve.DCalls = 1
		}
		if _, err := insertLedger(ctx, c, reserve); err != nil {
			return err
		}
		gsha, gjson := ep.GuardSHA, ep.GuardJSON
		if gsha == "" {
			gsha, gjson = guardSHA, string(guardJSON)
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET claim_seq=?,claim_job_id=?,claim_attempt_id=?,state='claimed',guard_sha=?,guard_json=? WHERE work_key=? AND epoch=?",
			seq, job.ID, req.AttemptID, gsha, gjson, req.WorkKey, req.Epoch); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason='' WHERE work_key=?", string(model.WorkClaimed), req.WorkKey); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_tasks SET outcome='claimed' WHERE job_id=? AND work_key=?", job.ID, req.WorkKey); err != nil {
			return err
		}
		a, err := loadAttempt(ctx, c, req.AttemptID)
		if err != nil {
			return err
		}
		claim = model.Claim{Attempt: a.record(), Token: model.ClaimToken(seq)}
		return nil
	})
	if err != nil {
		return model.Claim{}, err
	}
	return claim, nil
}

// releaseOrHold looks at the unresolved attempt that currently holds the epoch's claim: a live
// holder keeps it (claim_held); an expired one is recovered to unknown in this transaction.
func releaseOrHold(ctx context.Context, c querier, ep epochRow, now time.Time, self string) error {
	if ep.ClaimAttempt == "" {
		return nil
	}
	prev, err := loadAttempt(ctx, c, ep.ClaimAttempt)
	if err != nil {
		return err
	}
	// Queued remote work outlives the short processing lease. Only the original
	// claim may settle it; expiry never authorizes another paid dispatch.
	if prev.Status == "queued" {
		return reasoned(model.ErrConflict, model.ReasonClaimHeld)
	}
	// An accepted, unselected result is processed under the claim as well: a live holder keeps it
	// whatever the provider status says. A rejected result (not accepted) holds nothing.
	pending := prev.Status == "intent" || (prev.Status == "ok" && prev.Accepted && ep.SelectedAttempt == "")
	if !pending {
		return nil
	}
	holderID := prev.JobID
	if prev.Status != "intent" && ep.ClaimJob != "" {
		holderID = ep.ClaimJob // a reclaim moves the processing right to another job
	}
	holder, err := loadJob(ctx, c, holderID)
	if err != nil {
		return err
	}
	if holder.live(now) {
		return reasoned(model.ErrConflict, model.ReasonClaimHeld)
	}
	if prev.Status == "intent" {
		return markUnknown(ctx, c, prev, now)
	}
	return nil
}

// refuseLiveAccepted stops a new paid attempt over an accepted, unselected result whose output is
// still usable: that result is recovered with ReclaimAccepted, or explicitly released by its
// holder with ReleaseAccepted (no job, not even the holder, bypasses this). A result whose output was tombstoned no longer blocks a retry.
func refuseLiveAccepted(ctx context.Context, c querier, work workRow, ep epochRow, self string) error {
	if ep.SelectedAttempt != "" {
		return nil
	}
	atts, err := attemptsOf(ctx, c, ep.WorkKey, ep.Epoch)
	if err != nil {
		return err
	}
	for i := range atts {
		if atts[i].Status == "ok" && atts[i].Accepted {
			live, err := acceptedLive(ctx, c, work, ep, &atts[i])
			if err != nil {
				return err
			}
			if live {
				return reasoned(model.ErrConflict, model.ReasonClaimHeld)
			}
		}
	}
	return nil
}

func (s *Store) LoadWork(ctx context.Context, auth model.Auth, workKey string) (storage.WorkDetail, error) {
	var d storage.WorkDetail
	err := s.snapshot(ctx, func(c querier) error {
		w, err := loadWork(ctx, c, workKey)
		if err != nil {
			return err
		}
		if w.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, w.Space, false, workKey); err != nil {
			return err
		}
		d.Work = w.record()
		rows, err := c.QueryContext(ctx, "SELECT epoch FROM extraction_epochs WHERE work_key=? ORDER BY epoch", workKey)
		if err != nil {
			return err
		}
		var epochs []int64
		for rows.Next() {
			var e int64
			if err := rows.Scan(&e); err != nil {
				rows.Close()
				return err
			}
			epochs = append(epochs, e)
		}
		rows.Close()
		for _, e := range epochs {
			ep, err := loadEpoch(ctx, c, workKey, e)
			if err != nil {
				return err
			}
			atts, err := attemptsOf(ctx, c, workKey, e)
			if err != nil {
				return err
			}
			det := storage.EpochDetail{Epoch: e, State: ep.State, ClaimSeq: ep.ClaimSeq, GuardSHA256: ep.GuardSHA, SelectedAttemptID: ep.SelectedAttempt, SelectedOutputSHA: ep.SelectedSHA}
			for _, a := range atts {
				det.Attempts = append(det.Attempts, a.record())
			}
			d.Epochs = append(d.Epochs, det)
		}
		return nil
	})
	return d, err
}

// ListUnfinished lists the works of a job whose current epoch still needs processing without a
// new provider call: a dispatched attempt without a result, or an accepted result without a
// selection.
func (s *Store) ListUnfinished(ctx context.Context, auth model.Auth, jobID string) ([]string, error) {
	var out []string
	err := s.snapshot(ctx, func(c querier) error {
		job, err := loadJob(ctx, c, jobID)
		if err != nil {
			return err
		}
		if job.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, job.Space, false, jobID); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, `SELECT DISTINCT t.work_key FROM extraction_tasks t
 JOIN extraction_work w ON w.work_key=t.work_key
 JOIN extraction_epochs e ON e.work_key=w.work_key AND e.epoch=w.current_epoch
 WHERE t.job_id=? AND e.selected_attempt_id IS NULL AND EXISTS(SELECT 1 FROM extraction_attempts a WHERE a.work_key=e.work_key AND a.epoch=e.epoch AND (a.status IN ('intent','queued') OR (a.status='ok' AND a.accepted=1)))
 ORDER BY t.work_key`, jobID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			out = append(out, k)
		}
		return rows.Err()
	})
	sort.Strings(out)
	return out, err
}

var _ = sql.ErrNoRows
