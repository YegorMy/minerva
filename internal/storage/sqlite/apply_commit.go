package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
)

func (s *Store) ClaimApply(ctx context.Context, auth model.Auth, applyID, owner string, ttl time.Duration) (model.ApplyFence, error) {
	if owner == "" || ttl <= 0 {
		return model.ApplyFence{}, model.ErrInvalid
	}
	var out model.ApplyFence
	err := s.txn(ctx, "apply_claim", func(c querier) error {
		r, err := s.authApply(ctx, c, auth, applyID, true)
		if err != nil {
			return err
		}
		switch r.State {
		case model.ApplyCommitted:
			out = model.ApplyFence{ApplyID: r.ID, ClaimSeq: r.ClaimSeq}
			return nil
		case model.ApplyStaleState:
			return stale(model.ReasonCode(r.Reason))
		case model.ApplyRejected:
			return reasoned(model.ErrConflict, model.ReasonCode(r.Reason))
		}
		now := time.Now()
		if r.leaseLive(now) {
			return model.ErrConflict // busy
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_applies SET claim_seq=claim_seq+1,claim_owner=?,claim_expires_at=? WHERE apply_id=? AND claim_seq=?",
			owner, ts(now.Add(ttl)), r.ID, r.ClaimSeq); err != nil {
			return err
		}
		out = model.ApplyFence{ApplyID: r.ID, ClaimSeq: r.ClaimSeq + 1}
		return nil
	})
	if err != nil {
		return model.ApplyFence{}, err
	}
	return out, nil
}

// fenceOK requires the live claim of exactly this fence.
func (r applyRow) fenceOK(f model.ApplyFence, now time.Time) bool {
	return f.ApplyID == r.ID && f.ClaimSeq > 0 && f.ClaimSeq == r.ClaimSeq && r.leaseLive(now)
}

func (s *Store) RecordApplyOutcome(ctx context.Context, auth model.Auth, fence model.ApplyFence, o model.ApplyOutcome) error {
	verify := o.State == model.ApplyCommitted || o.Outcome == model.OutcomeApplied || o.Outcome == model.OutcomeEmptyApplied
	if !verify {
		switch o.State {
		case model.ApplyStaleState, model.ApplyRejected:
			if o.Reason == "" {
				return model.ErrInvalid
			}
		case model.ApplyCommitUnknown:
		default:
			return model.ErrInvalid
		}
	}
	return s.txn(ctx, "apply_outcome", func(c querier) error {
		r, err := s.authApply(ctx, c, auth, fence.ApplyID, verify == false)
		if err != nil {
			return err
		}
		if verify {
			// verification only: the marker must exist already; nothing is ever written here
			if r.State != model.ApplyCommitted || r.Outcome == "" || (o.Outcome != "" && o.Outcome != r.Outcome) {
				return model.ErrConflict
			}
			return nil
		}
		if !r.fenceOK(fence, time.Now()) || (r.State != model.ApplyIntended && r.State != model.ApplyCommitUnknown) {
			return stale(model.ReasonApplyFenceLost)
		}
		reason := o.Reason
		if o.State == model.ApplyCommitUnknown && reason == "" {
			reason = model.ReasonCommitUnknown
		}
		_, err = c.ExecContext(ctx, "UPDATE extraction_applies SET state=?,reason=? WHERE apply_id=? AND claim_seq=? AND state IN ('intended','commit_unknown')",
			o.State, string(reason), r.ID, fence.ClaimSeq)
		return err
	})
}

func (s *Store) ApplyGuarded(ctx context.Context, auth model.Auth, applyID string, fence model.ApplyFence) (model.GuardedApplyResult, error) {
	var res model.GuardedApplyResult
	err := s.txn(ctx, "apply_guarded", func(c querier) error {
		var err error
		res, err = s.applyGuardedTx(ctx, c, auth, applyID, fence)
		return err
	})
	if err != nil {
		return model.GuardedApplyResult{}, err
	}
	return res, nil
}

func memberUnique(k model.MemberKey) string { return k.Kind + ":" + k.Local }

func partial() error { return reasoned(model.ErrConflict, model.ReasonApplyPartial) }

func (s *Store) applyGuardedTx(ctx context.Context, c querier, auth model.Auth, applyID string, fence model.ApplyFence) (model.GuardedApplyResult, error) {
	var zero model.GuardedApplyResult
	r, err := s.authApply(ctx, c, auth, applyID, false)
	if err != nil {
		return zero, err
	}
	if r.State == model.ApplyCommitted {
		if r.Outcome == "" {
			return zero, partial()
		}
		p, err := s.readPlanTx(ctx, c, auth, r)
		if err != nil {
			return zero, err
		}
		return s.replayApplyTx(ctx, c, auth, r, p)
	}
	switch r.State {
	case model.ApplyStaleState:
		return zero, stale(model.ReasonCode(r.Reason))
	case model.ApplyRejected:
		return zero, reasoned(model.ErrConflict, model.ReasonCode(r.Reason))
	}
	now := time.Now()
	if !r.fenceOK(fence, now) {
		return zero, stale(model.ReasonApplyFenceLost)
	}
	if err := s.authorizeSpace(ctx, auth, r.Space, true, applyID); err != nil {
		return zero, err
	}
	var guard model.ApplyGuard
	if json.Unmarshal([]byte(r.GuardJSON), &guard) != nil || len(guard.Parts) != 1 {
		return zero, model.ErrConflict
	}
	we := model.WorkEpoch{WorkKey: guard.Parts[0].WorkKey, Epoch: guard.Parts[0].Epoch}
	// the persisted guard against the world, in this very transaction
	if cur, err := loadWork(ctx, c, we.WorkKey); err != nil {
		return zero, err
	} else if cur.CurrentEpoch != we.Epoch {
		return zero, stale(model.ReasonSupersededEpoch) // a first commit of a superseded epoch writes nothing
	}
	if err := jobPolicyTx(ctx, c, r.JobID); err != nil {
		return zero, err
	}
	chk, err := s.recheckTx(ctx, c, auth, we)
	if err != nil {
		return zero, err
	}
	if !chk.Current {
		return zero, stale(chk.Reason)
	}
	p, err := s.readPlanTx(ctx, c, auth, r)
	if err != nil {
		return zero, err
	}
	if len(p.Outputs) != 1 {
		return zero, model.ErrInvalid
	}
	if err := s.checkLayoutTx(ctx, c, auth, we, p.Outputs[0].OutputSHA256); err != nil {
		return zero, err
	}
	if err := staticShape(p); err != nil {
		return zero, err
	}
	if err := s.staticBoundsTx(ctx, c, p, we); err != nil {
		return zero, err
	}
	cp := p.Canonical()
	ws, err := p.Materialize()
	if err != nil {
		return zero, err
	}
	// receipts without a marker are never completed
	for _, w := range ws {
		if _, _, _, _, err := replayLookup(ctx, c, auth.Principal, w.RequestID); err == nil {
			return zero, partial()
		} else if !errors.Is(err, sql.ErrNoRows) {
			return zero, err
		}
	}
	var unitState string
	if err := c.QueryRowContext(ctx, "SELECT state FROM extraction_window_units WHERE work_key=? AND epoch=? AND apply_id=?", we.WorkKey, we.Epoch, r.ID).Scan(&unitState); err != nil {
		return zero, err
	}
	if unitState != "planned" {
		return zero, partial()
	}
	for _, m := range cp.Members {
		var other string
		err := c.QueryRowContext(ctx, "SELECT apply_id FROM extraction_owned WHERE work_key=? AND epoch=? AND member_unique=?", we.WorkKey, we.Epoch, memberUnique(m.Key)).Scan(&other)
		if err == nil {
			return zero, reasoned(model.ErrConflict, model.ReasonRequestConflict) // a member is installed once
		} else if !errors.Is(err, sql.ErrNoRows) {
			return zero, err
		}
	}
	// members in plan order; a group is atomic
	refs := map[model.MemberKey]model.MemoryRef{}
	var receipts []model.MemberReceipt
	for i, m := range cp.Members {
		w := ws[i]
		for _, k := range m.SupersedesKeys {
			w.Supersedes = append(w.Supersedes, refs[k])
		}
		br, err := s.rememberTx(ctx, c, auth, w, rememberOpts{Now: now})
		if err != nil {
			if p.Kind == model.PlanGroup && errors.Is(err, model.ErrConflict) {
				return zero, reasoned(model.ErrConflict, model.ReasonGroupOutcomeIncompatible)
			}
			return zero, err
		}
		if p.Kind == model.PlanGroup && br.Status != m.Status {
			return zero, reasoned(model.ErrConflict, model.ReasonGroupOutcomeIncompatible)
		}
		refs[m.Key] = br.Ref
		receipts = append(receipts, model.MemberReceipt{Key: m.Key, BeliefReceipt: br})
		var spans []model.SpanRef
		for _, e := range m.Write.Evidence {
			if e.Span != nil {
				spans = append(spans, *e.Span)
			}
		}
		kj, _ := json.Marshal(m.Key)
		ej, _ := json.Marshal(spans)
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_owned(apply_id,work_key,epoch,member_unique,member_key_json,ref_id,ref_revision,evidence_json) VALUES(?,?,?,?,?,?,?,?)`,
			r.ID, we.WorkKey, we.Epoch, memberUnique(m.Key), string(kj), br.Ref.ID, br.Ref.Revision, string(ej)); err != nil {
			return zero, err
		}
	}
	outcome := model.OutcomeApplied
	if len(cp.Members) == 0 {
		outcome = model.OutcomeEmptyApplied
	}
	if _, err := c.ExecContext(ctx, "UPDATE extraction_window_units SET state='committed' WHERE work_key=? AND epoch=? AND apply_id=?", we.WorkKey, we.Epoch, r.ID); err != nil {
		return zero, err
	}
	if err := s.installTx(ctx, c, p, we, outcome); err != nil {
		return zero, err
	}
	if err := bumpWatermark(ctx, c, "memory"); err != nil {
		return zero, err
	}
	if _, err := c.ExecContext(ctx, "INSERT INTO audit_events(principal,operation,target_id,recorded_at) VALUES(?,?,?,?)", auth.Principal, "extraction.apply", r.ID, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return zero, err
	}
	if _, err := c.ExecContext(ctx, "UPDATE extraction_applies SET state='committed',outcome=?,reason='' WHERE apply_id=?", outcome, r.ID); err != nil {
		return zero, err
	}
	return model.GuardedApplyResult{Receipts: receipts, Outcome: outcome}, nil
}

// installTx records the installation progress of the window after one unit committed: lineage
// CAS-increment, installation row, Complete (only the last planned unit sets it), work state and
// the applied manifest.
func (s *Store) installTx(ctx context.Context, c querier, p model.ApplyPlan, we model.WorkEpoch, unitOutcome string) error {
	src := p.Sources[0]
	var version int64
	err := c.QueryRowContext(ctx, "SELECT ownership_version FROM extraction_lineage WHERE space_id=? AND principal=? AND conversation_id=?", p.SpaceID, p.Principal, src.ConversationID).Scan(&version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := c.ExecContext(ctx, "INSERT INTO extraction_lineage(space_id,principal,conversation_id,ownership_version,first_source_digest) VALUES(?,?,?,1,?)", p.SpaceID, p.Principal, src.ConversationID, src.SourceDigest); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		res, err := c.ExecContext(ctx, "UPDATE extraction_lineage SET ownership_version=ownership_version+1 WHERE space_id=? AND principal=? AND conversation_id=? AND ownership_version=?", p.SpaceID, p.Principal, src.ConversationID, version)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return stale(model.ReasonGuardSetChanged)
		}
	}
	work, err := loadWork(ctx, c, we.WorkKey)
	if err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO extraction_window_install(space_id,principal,conversation_id,config_id,work_key,epoch,window_key,install,outcome,complete,source_digest)
 VALUES(?,?,?,?,?,?,?,'','',0,?)`, p.SpaceID, p.Principal, src.ConversationID, p.ConfigID, we.WorkKey, we.Epoch, work.WindowKey, src.SourceDigest); err != nil {
		return err
	}
	var planned int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_window_units WHERE work_key=? AND epoch=? AND state='planned'", we.WorkKey, we.Epoch).Scan(&planned); err != nil {
		return err
	}
	if planned != 0 {
		return nil
	}
	var owned int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_owned WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&owned); err != nil {
		return err
	}
	outcome, state := model.OutcomeApplied, model.WorkApplied
	if owned == 0 {
		outcome, state = model.OutcomeEmptyApplied, model.WorkEmptyApplied
	}
	if _, err := c.ExecContext(ctx, "UPDATE extraction_window_install SET install=?,outcome=?,complete=1 WHERE space_id=? AND principal=? AND conversation_id=? AND config_id=? AND work_key=? AND epoch=?",
		model.InstallActive, outcome, p.SpaceID, p.Principal, src.ConversationID, p.ConfigID, we.WorkKey, we.Epoch); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, "UPDATE extraction_work SET state=?,reason='' WHERE work_key=? AND current_epoch=?", string(state), we.WorkKey, we.Epoch); err != nil {
		return err
	}
	return advanceAppliedTx(ctx, c, p, src)
}

// advanceAppliedTx moves applied_manifest to the observed manifest only when EVERY window of
// that observed manifest is Complete under the plan configuration in this transaction.
func advanceAppliedTx(ctx context.Context, c querier, p model.ApplyPlan, src model.PlanSource) error {
	var obs, wjson, status string
	err := c.QueryRowContext(ctx, "SELECT observed_manifest,observed_windows_json,source_status FROM extraction_progress WHERE space_id=? AND principal=? AND conversation_id=?",
		p.SpaceID, p.Principal, src.ConversationID).Scan(&obs, &wjson, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != string(model.ReadOK) || obs == "" || obs != src.SourceDigest {
		return nil
	}
	var keys []string
	if json.Unmarshal([]byte(wjson), &keys) != nil || len(keys) == 0 {
		return nil
	}
	for _, k := range keys {
		wk := model.WorkKey(p.SpaceID, p.Principal, src.ConversationID, model.WindowKey(k), p.ConfigID)
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_window_install WHERE work_key=? AND config_id=? AND complete=1 AND source_digest=?", wk, p.ConfigID, obs).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
	_, err = c.ExecContext(ctx, "UPDATE extraction_progress SET applied_manifest=? WHERE space_id=? AND principal=? AND conversation_id=?", obs, p.SpaceID, p.Principal, src.ConversationID)
	return err
}
