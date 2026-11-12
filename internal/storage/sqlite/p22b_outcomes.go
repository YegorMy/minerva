package sqlite

// RFC-014 P2.2b-b1: processing fence, immutable mappings and window outcomes (migration 008).
// Nothing here applies anything: no canonical write, no installation, no lineage.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var (
	_ storage.OutcomeStore = (*Store)(nil)
	_ storage.JobsStore    = (*Store)(nil)
)

// checkFence requires the live lease of exactly the fenced acquisition: same job, owner and term.
func checkFence(job jobRow, f model.ProcessingFence) error {
	if f.JobID != job.ID || f.LeaseTerm < 1 || job.LeaseTerm != f.LeaseTerm || job.LeaseOwner != f.Owner || !job.live(time.Now()) {
		return stale(model.ReasonFenceLost)
	}
	return nil
}

func (s *Store) fenceJob(ctx context.Context, c querier, auth model.Auth, f model.ProcessingFence) (jobRow, error) {
	job, err := s.authJob(ctx, c, auth, f.JobID, true)
	if err != nil {
		return job, err
	}
	return job, checkFence(job, f)
}

func (s *Store) AcquireProcessingLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) (model.ProcessingFence, error) {
	return s.acquireLease(ctx, auth, jobID, owner, ttl, true)
}

func (s *Store) RenewLease(ctx context.Context, auth model.Auth, fence model.ProcessingFence, ttl time.Duration) error {
	if ttl <= 0 {
		return model.ErrInvalid
	}
	return s.txn(ctx, "renew", func(c querier) error {
		job, err := s.authJob(ctx, c, auth, fence.JobID, true)
		if err != nil {
			return err
		}
		if err := checkFence(job, fence); err != nil {
			return reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_jobs SET lease_expires_at=? WHERE id=? AND lease_term=?", ts(time.Now().Add(ttl)), job.ID, fence.LeaseTerm)
		return err
	})
}

func (s *Store) AdmitAndClaimFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, req model.AdmitRequest) (model.Claim, error) {
	return s.admitAndClaim(ctx, auth, fence.JobID, req, &fence)
}

func (s *Store) ReclaimAcceptedFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, we model.WorkEpoch) (model.ClaimToken, error) {
	return s.reclaimAccepted(ctx, auth, fence.JobID, we, &fence)
}

func (s *Store) LoadJob(ctx context.Context, auth model.Auth, jobID string) (model.JobRecord, error) {
	var rec model.JobRecord
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		rec, err = s.loadJobTx(ctx, c, auth, jobID)
		return err
	})
	if err != nil {
		return model.JobRecord{}, err
	}
	return rec, nil
}

// loadJobTx is LoadJob inside the caller's transaction.
func (s *Store) loadJobTx(ctx context.Context, c querier, auth model.Auth, jobID string) (model.JobRecord, error) {
	var rec model.JobRecord
	err := func() error {
		var cfg, scope, budget, created string
		var apply int
		err := c.QueryRowContext(ctx, "SELECT id,space_id,principal,config_id,config_json,scope_json,ledger_id,price_table_id,budget_json,apply_enabled,state,created_at FROM extraction_jobs WHERE id=?", jobID).
			Scan(&rec.ID, &rec.SpaceID, &rec.Principal, &rec.ConfigID, &cfg, &scope, &rec.LedgerID, &rec.PriceTableID, &budget, &apply, &rec.State, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		if err != nil {
			return err
		}
		if rec.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, rec.SpaceID, false, jobID); err != nil {
			return err
		}
		if json.Unmarshal([]byte(cfg), &rec.Config) != nil || json.Unmarshal([]byte(scope), &rec.Scope) != nil || json.Unmarshal([]byte(budget), &rec.Budget) != nil {
			return model.ErrConflict
		}
		rec.ApplyEnabled = apply != 0
		rec.CreatedAt = parseTS(created)
		return nil
	}()
	if err != nil {
		return model.JobRecord{}, err
	}
	return rec, nil
}

// ---------------------------------------------------------------- mapping

func validCounts(cs []model.ReasonCount) bool {
	for i, c := range cs {
		if c.N < 0 || c.Reason == "" || (i > 0 && cs[i-1].Reason >= c.Reason) {
			return false
		}
	}
	return true
}

func validateMapping(rec model.MappingRecord, body []byte) error {
	if err := rec.WorkEpoch.Validate(); err != nil {
		return err
	}
	if !isHex64(rec.OutputSHA256) || !isHex64(rec.BodySHA256) || rec.MapperID == "" || rec.ConfigID == "" || len(body) == 0 || shaHex(body) != rec.BodySHA256 {
		return model.ErrInvalid
	}
	if rec.ItemsTotal < 0 || rec.ItemsAccepted < 0 || rec.ItemsRejected < 0 || rec.ItemsTotal != rec.ItemsAccepted+rec.ItemsRejected ||
		!validCounts(rec.Counts) || !validCounts(rec.EvidenceCauses) {
		return model.ErrInvalid
	}
	switch rec.Outcome {
	case "empty":
		if rec.ItemsTotal != 0 {
			return model.ErrInvalid
		}
	case "all_rejected":
		if rec.ItemsAccepted != 0 || rec.ItemsRejected == 0 {
			return model.ErrInvalid
		}
	case "mapped":
		if rec.ItemsAccepted == 0 {
			return model.ErrInvalid
		}
	default:
		return model.ErrInvalid
	}
	if err := rec.CheckBody(body); err != nil {
		return err
	}
	return nil
}

func (s *Store) RecordMapping(ctx context.Context, auth model.Auth, rec model.MappingRecord, body []byte, fence model.ProcessingFence) error {
	if err := validateMapping(rec, body); err != nil {
		return err
	}
	digest := digestJSON(rec)
	counts, _ := json.Marshal(rec.Counts)
	causes, _ := json.Marshal(rec.EvidenceCauses)
	return s.txn(ctx, "record_mapping", func(c querier) error {
		job, err := s.fenceJob(ctx, c, auth, fence)
		if err != nil {
			return err
		}
		work, err := loadWork(ctx, c, rec.WorkKey)
		if err != nil {
			return err
		}
		member, err := taskExists(ctx, c, job.ID, work.Key)
		if err != nil {
			return err
		}
		if work.Principal != job.Principal || work.Space != job.Space || !member {
			return model.ErrDenied
		}
		// the mapper is the one of the STORED config of the work (job.ConfigID == work.ConfigID is not bypassed)
		if work.ConfigID != job.ConfigID || rec.ConfigID != work.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		var cfgJSON string
		if err := c.QueryRowContext(ctx, "SELECT config_json FROM extraction_jobs WHERE id=?", job.ID).Scan(&cfgJSON); err != nil {
			return err
		}
		var cfg model.ExtractionConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			return err
		}
		if cfg.MapperID() != rec.MapperID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		ep, err := loadEpoch(ctx, c, rec.WorkKey, rec.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt == "" {
			return model.ErrConflict // nothing selected: nothing to map
		}
		if ep.SelectedSHA != rec.OutputSHA256 {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict)
		}
		var have string
		err = c.QueryRowContext(ctx, "SELECT record_sha256 FROM extraction_mappings WHERE work_key=? AND epoch=? AND selected_output_sha=? AND mapper_id=?",
			rec.WorkKey, rec.Epoch, rec.OutputSHA256, rec.MapperID).Scan(&have)
		switch {
		case err == nil:
			if have != digest {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			return nil // replay: auth and fence were re-checked, nothing is rewritten
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		deps, err := guardClosure(ep.GuardJSON)
		if err != nil {
			return err
		}
		blob := model.ArtifactBlob{SHA256: rec.BodySHA256, SpaceID: work.Space, Principal: work.Principal, Kind: artifactMapping, Body: body}
		for _, d := range deps {
			blob.SourceDeps = append(blob.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: d})
		}
		if err := s.putArtifactTx(ctx, c, auth, blob, model.EpochRoot(rec.WorkEpoch)); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_mappings(work_key,epoch,selected_output_sha,mapper_id,config_id,job_id,lease_term,outcome,items_total,items_accepted,items_rejected,counts_json,evidence_causes_json,body_sha256,record_sha256,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, rec.WorkKey, rec.Epoch, rec.OutputSHA256, rec.MapperID, rec.ConfigID, job.ID, fence.LeaseTerm, rec.Outcome,
			rec.ItemsTotal, rec.ItemsAccepted, rec.ItemsRejected, string(counts), string(causes), rec.BodySHA256, digest, ts(time.Now())); err != nil {
			return err
		}
		state, reason := model.WorkMapped, model.ReasonCode("")
		switch rec.Outcome {
		case "empty":
			reason = model.ReasonWindowEmptyOK
		case "all_rejected":
			state, reason = model.WorkRejectedAll, model.ReasonAllItemsRejected
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason=? WHERE work_key=? AND current_epoch=?", string(state), string(reason), rec.WorkKey, rec.Epoch)
		return err
	})
}

// loadMappingRow reads the metadata of a mapping; mapperID "" matches any mapper.
func loadMappingRow(ctx context.Context, c querier, we model.WorkEpoch, sha, mapperID string) (model.MappingRecord, bool, error) {
	var r model.MappingRecord
	var counts, causes string
	err := c.QueryRowContext(ctx, `SELECT mapper_id,config_id,outcome,items_total,items_accepted,items_rejected,counts_json,evidence_causes_json,body_sha256 FROM extraction_mappings
 WHERE work_key=? AND epoch=? AND selected_output_sha=? AND (?='' OR mapper_id=?) ORDER BY mapper_id LIMIT 1`, we.WorkKey, we.Epoch, sha, mapperID, mapperID).
		Scan(&r.MapperID, &r.ConfigID, &r.Outcome, &r.ItemsTotal, &r.ItemsAccepted, &r.ItemsRejected, &counts, &causes, &r.BodySHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if json.Unmarshal([]byte(counts), &r.Counts) != nil || json.Unmarshal([]byte(causes), &r.EvidenceCauses) != nil {
		return r, false, model.ErrConflict
	}
	r.WorkEpoch, r.OutputSHA256 = we, sha
	return r, true, nil
}

func (s *Store) LoadMapping(ctx context.Context, auth model.Auth, we model.WorkEpoch, selectedOutputSHA, mapperID string) (model.MappingRecord, []byte, error) {
	if err := we.Validate(); err != nil {
		return model.MappingRecord{}, nil, err
	}
	var rec model.MappingRecord
	var body []byte
	var bodyErr error
	err := s.snapshot(ctx, func(c querier) error {
		work, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, false, we.WorkKey); err != nil {
			return err
		}
		r, ok, err := loadMappingRow(ctx, c, we, selectedOutputSHA, mapperID)
		if err != nil {
			return err
		}
		if !ok {
			return model.ErrNotFound
		}
		rec = r
		body, bodyErr = s.readArtifactTx(ctx, c, auth, r.BodySHA256, model.EpochRoot(we))
		return nil
	})
	if err != nil {
		return model.MappingRecord{}, nil, err
	}
	switch {
	case bodyErr == nil:
		return rec, body, nil
	case errors.Is(bodyErr, model.ErrDeleted):
		return rec, nil, model.ErrDeleted // metadata stays, the body is a hole
	default:
		return model.MappingRecord{}, nil, bodyErr
	}
}

// ---------------------------------------------------------------- reject

func (s *Store) RejectAccepted(ctx context.Context, auth model.Auth, rec model.SchemaInvalid, fence model.ProcessingFence) error {
	if err := rec.WorkEpoch.Validate(); err != nil {
		return err
	}
	if rec.AttemptID == "" || !isHex64(rec.OutputSHA256) || rec.Reason == "" {
		return model.ErrInvalid
	}
	return s.txn(ctx, "reject_accepted", func(c querier) error {
		job, err := s.fenceJob(ctx, c, auth, fence)
		if err != nil {
			return err
		}
		work, err := loadWork(ctx, c, rec.WorkKey)
		if err != nil {
			return err
		}
		member, err := taskExists(ctx, c, job.ID, work.Key)
		if err != nil {
			return err
		}
		if work.Principal != job.Principal || work.Space != job.Space || !member {
			return model.ErrDenied
		}
		// replay compares the whole immutable identity
		var sha, reason, cause string
		err = c.QueryRowContext(ctx, "SELECT output_sha,reason,cause FROM extraction_window_outcomes WHERE work_key=? AND epoch=? AND attempt_id=?", rec.WorkKey, rec.Epoch, rec.AttemptID).Scan(&sha, &reason, &cause)
		switch {
		case err == nil:
			if sha != rec.OutputSHA256 || reason != string(rec.Reason) || cause != string(rec.Cause) {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if rec.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, rec.WorkKey, rec.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedAttempt != "" {
			return reasoned(model.ErrConflict, model.ReasonReuseCompleted)
		}
		if ep.ClaimJob != fence.JobID || ep.ClaimAttempt != rec.AttemptID {
			return stale(model.ReasonFenceLost)
		}
		att, err := loadAttempt(ctx, c, rec.AttemptID)
		if err != nil {
			return err
		}
		if att.WorkKey != rec.WorkKey || att.Epoch != rec.Epoch || att.Status != "ok" || !att.Accepted || att.OutputSHA != rec.OutputSHA256 {
			return model.ErrInvalid
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_attempts SET accepted=0,disposition=? WHERE id=?", string(rec.Reason), att.ID); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_epochs SET claim_seq=claim_seq+1,claim_job_id=NULL,claim_attempt_id=NULL,state='open' WHERE work_key=? AND epoch=? AND claim_seq=?", rec.WorkKey, rec.Epoch, ep.ClaimSeq); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_window_outcomes(work_key,epoch,attempt_id,output_sha,reason,cause,job_id,lease_term,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			rec.WorkKey, rec.Epoch, rec.AttemptID, rec.OutputSHA256, string(rec.Reason), string(rec.Cause), job.ID, fence.LeaseTerm, ts(time.Now())); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason=? WHERE work_key=?", string(model.WorkFailed), string(rec.Reason), rec.WorkKey)
		return err
	})
}

// ---------------------------------------------------------------- outcome read model

func (s *Store) LoadOutcome(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowOutcome, error) {
	if err := we.Validate(); err != nil {
		return model.WindowOutcome{}, err
	}
	var out model.WindowOutcome
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		out, err = s.outcomeTx(ctx, c, auth, we)
		return err
	})
	if err != nil {
		return model.WindowOutcome{}, err
	}
	return out, nil
}

// outcomeTx is LoadOutcome inside the caller's transaction.
func (s *Store) outcomeTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch) (model.WindowOutcome, error) {
	out := model.WindowOutcome{WorkEpoch: we}
	err := func() error {
		work, err := loadWork(ctx, c, we.WorkKey)
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, false, we.WorkKey); err != nil {
			return err
		}
		ep, err := loadEpoch(ctx, c, we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		out.ConfigID = work.ConfigID
		if ep.SelectedSHA != "" {
			m, ok, err := loadMappingRow(ctx, c, we, ep.SelectedSHA, "")
			if err != nil {
				return err
			}
			if ok {
				return s.mappedOutcome(ctx, c, auth, &out, m, ep)
			}
		}
		var att, sha, reason, cause string
		err = c.QueryRowContext(ctx, "SELECT attempt_id,output_sha,reason,cause FROM extraction_window_outcomes WHERE work_key=? AND epoch=? ORDER BY created_at DESC LIMIT 1", we.WorkKey, we.Epoch).Scan(&att, &sha, &reason, &cause)
		if err == nil {
			out.Class, out.AttemptID, out.OutputSHA256, out.Reason, out.Cause = model.OutcomeSchemaInvalid, att, sha, model.ReasonCode(reason), model.ReasonCode(cause)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if ep.SelectedAttempt != "" {
			out.Class, out.AttemptID, out.OutputSHA256 = model.OutcomeSelected, ep.SelectedAttempt, ep.SelectedSHA
			if chk, err := s.recheckTx(ctx, c, auth, we); err == nil && !chk.Current {
				out.Currency = chk.Reason
			}
			return nil
		}
		atts, err := attemptsOf(ctx, c, we.WorkKey, we.Epoch)
		if err != nil || len(atts) == 0 {
			return err
		}
		last := atts[len(atts)-1]
		out.AttemptID = last.ID
		switch {
		case last.Status == "intent", last.Status == "queued", last.Status == "ok" && last.Accepted:
			out.Class = model.OutcomeInFlight
		case last.Status == "failed":
			out.Class = model.OutcomeFailed
		case last.Status == "unknown":
			out.Class = model.OutcomeUnknown
		case last.Status == "cancelled":
			out.Class = model.OutcomeCancelled
		}
		return nil
	}()
	if err != nil {
		return model.WindowOutcome{}, err
	}
	return out, nil
}

// mappedOutcome fills the outcome of a recorded mapping; a hole (denied or deleted body or source)
// is reported as such, never as an empty result.
func (s *Store) mappedOutcome(ctx context.Context, c querier, auth model.Auth, out *model.WindowOutcome, m model.MappingRecord, ep epochRow) error {
	we := out.WorkEpoch
	out.Mapping, out.AttemptID, out.OutputSHA256, out.MapperID, out.ConfigID = &m, ep.SelectedAttempt, m.OutputSHA256, m.MapperID, m.ConfigID
	switch m.Outcome {
	case "empty":
		out.Class, out.Reason = model.OutcomeEmpty, model.ReasonWindowEmptyOK
	case "all_rejected":
		out.Class, out.Reason = model.OutcomeAllRejected, model.ReasonAllItemsRejected
	default:
		out.Class = model.OutcomeMapped
		if m.ItemsRejected > 0 {
			out.Class = model.OutcomePartial
		}
	}
	hole := func(err error) error {
		switch {
		case errors.Is(err, model.ErrDenied):
			out.Class, out.Reason, out.Mapping, out.BodyAvailable = model.OutcomeDenied, model.ReasonGuardSourceDenied, nil, false
			return nil
		case errors.Is(err, model.ErrDeleted):
			out.Class, out.Reason, out.BodyAvailable = model.OutcomeUnavailable, model.ReasonSourceTombstoned, false
			return nil
		}
		return err
	}
	if _, err := s.readArtifactTx(ctx, c, auth, m.BodySHA256, model.EpochRoot(we)); err != nil {
		return hole(err)
	}
	out.BodyAvailable = true
	chk, err := s.recheckTx(ctx, c, auth, we)
	if err != nil {
		out.BodyAvailable = false
		return hole(err)
	}
	if !chk.Current {
		out.Currency = chk.Reason
		out.Class = model.OutcomeStale
		if chk.Reason == model.ReasonGuardSourceDenied || chk.Reason == model.ReasonGuardAuthRevoked {
			out.Class = model.OutcomeDenied
		}
	}
	return nil
}

func (s *Store) ListUnmapped(ctx context.Context, auth model.Auth, jobID string) ([]model.WorkEpoch, error) {
	var out []model.WorkEpoch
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
		rows, err := c.QueryContext(ctx, `SELECT w.work_key,w.current_epoch FROM extraction_tasks t
 JOIN extraction_work w ON w.work_key=t.work_key
 JOIN extraction_epochs e ON e.work_key=w.work_key AND e.epoch=w.current_epoch
 WHERE t.job_id=?
  AND NOT EXISTS(SELECT 1 FROM extraction_window_outcomes o WHERE o.work_key=e.work_key AND o.epoch=e.epoch)
  AND ( (e.selected_attempt_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM extraction_mappings m WHERE m.work_key=e.work_key AND m.epoch=e.epoch AND m.selected_output_sha=e.selected_output_sha))
     OR (e.selected_attempt_id IS NULL AND EXISTS(SELECT 1 FROM extraction_attempts a WHERE a.work_key=e.work_key AND a.epoch=e.epoch AND a.status='ok' AND a.accepted=1)) )
 ORDER BY w.work_key`, jobID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var we model.WorkEpoch
			if err := rows.Scan(&we.WorkKey, &we.Epoch); err != nil {
				return err
			}
			out = append(out, we)
		}
		return rows.Err()
	})
	sort.Slice(out, func(i, j int) bool { return out[i].WorkKey < out[j].WorkKey })
	return out, err
}
