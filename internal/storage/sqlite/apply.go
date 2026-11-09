package sqlite

// RFC-014 P2.3a phase A: apply storage (static first installation and resume, migration 009).
// Every mutation is one BEGIN IMMEDIATE transaction (Store.txn), so checks and effects are atomic
// across independent handles. Canonical belief writes go through rememberTx, the very body of
// the public Remember, so receipts, digests and replay are the same bytes.
//
// Static boundary of 3a (R1): the whole (space, principal, conversation) accepts exactly one
// configuration and one generation of every window; anything that would need a replacement is
// refused with held_policy_disabled. 3b lifts this.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/storage"
)

var _ storage.ApplyStore = (*Store)(nil)

// ---------------------------------------------------------------- mapping seam

// storedMappingBody decodes the stored mapping body strictly (model.DecodeMappingBody): version,
// shape and the Members/Dispositions/Outcome consistency are enforced there.
func storedMappingBody(raw []byte) (model.MappingBody, error) {
	b, err := model.DecodeMappingBody(raw)
	if err != nil {
		return b, reasoned(model.ErrConflict, model.ReasonRequestConflict)
	}
	return b, nil
}

// ---------------------------------------------------------------- rows

type applyRow struct {
	ID, Space, Principal, JobID, Kind, PlanSHA, PlanArtifact, GuardSHA, SetGuardSHA, GuardJSON, FencesJSON, FencesSHA string
	State, Outcome, Reason, ClaimOwner, ClaimExp                                                                      string
	ClaimSeq                                                                                                          int64
}

const applyCols = "apply_id,space_id,principal,job_id,kind,plan_sha,plan_artifact,guard_sha,set_guard_sha,guard_json,work_fences_json,work_fences_sha,state,outcome,reason,claim_owner,claim_expires_at,claim_seq"

func loadApplyRow(ctx context.Context, c querier, id string) (applyRow, error) {
	var r applyRow
	err := c.QueryRowContext(ctx, "SELECT "+applyCols+" FROM extraction_applies WHERE apply_id=?", id).
		Scan(&r.ID, &r.Space, &r.Principal, &r.JobID, &r.Kind, &r.PlanSHA, &r.PlanArtifact, &r.GuardSHA, &r.SetGuardSHA, &r.GuardJSON, &r.FencesJSON, &r.FencesSHA,
			&r.State, &r.Outcome, &r.Reason, &r.ClaimOwner, &r.ClaimExp, &r.ClaimSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return r, model.ErrNotFound
	}
	return r, err
}

func (r applyRow) record() (model.ApplyRecord, error) {
	rec := model.ApplyRecord{ApplyID: r.ID, PlanSHA256: r.PlanSHA, PlanArtifact: r.PlanArtifact, Principal: r.Principal, JobID: r.JobID, Kind: r.Kind,
		GuardSHA256: r.GuardSHA, SetGuardSHA256: r.SetGuardSHA, WorkFencesSHA256: r.FencesSHA, State: r.State, Outcome: r.Outcome, Reason: model.ReasonCode(r.Reason)}
	if json.Unmarshal([]byte(r.GuardJSON), &rec.Guard) != nil || json.Unmarshal([]byte(r.FencesJSON), &rec.WorkFences) != nil {
		return rec, model.ErrConflict
	}
	return rec, nil
}

// authApply loads an apply for its owner.
func (s *Store) authApply(ctx context.Context, c querier, auth model.Auth, id string, write bool) (applyRow, error) {
	r, err := loadApplyRow(ctx, c, id)
	if errors.Is(err, model.ErrNotFound) {
		return r, missingFor(auth)
	}
	if err != nil {
		return r, err
	}
	if r.Principal != auth.Principal {
		return applyRow{}, model.ErrDenied
	}
	return r, s.authorizeSpace(ctx, auth, r.Space, write, id)
}

func (r applyRow) leaseLive(now time.Time) bool { return r.ClaimOwner != "" && r.ClaimExp > ts(now) }

// readPlanTx reads the plan artifact through its apply root (authorization, AND deps, deletion).
func (s *Store) readPlanTx(ctx context.Context, c querier, auth model.Auth, r applyRow) (model.ApplyPlan, error) {
	body, err := s.readArtifactTx(ctx, c, auth, r.PlanArtifact, model.ArtifactRoot{Kind: "apply", ID: r.ID})
	if err != nil {
		return model.ApplyPlan{}, err
	}
	var p model.ApplyPlan
	if json.Unmarshal(body, &p) != nil || model.ApplyID(p) != r.ID || p.SHA256() != r.PlanSHA {
		return model.ApplyPlan{}, model.ErrConflict
	}
	return p, nil
}

// ---------------------------------------------------------------- static boundary (R1)

func heldPolicy() error { return reasoned(model.ErrConflict, model.ReasonHeldPolicyDisabled) }

// emptyForm: the one replacement shape 3a accepts, the valid empty window.
func emptyForm(p model.ApplyPlan) bool {
	return p.Kind == model.PlanReplacement && len(p.Outputs) == 1 && len(p.Members) == 0 && len(p.Retire) == 0 && len(p.Uninstall) == 0 && p.OwnershipVersion == 0
}

func staticShape(p model.ApplyPlan) error {
	switch p.Kind {
	case model.PlanItem, model.PlanGroup:
		if len(p.Retire) != 0 || len(p.Uninstall) != 0 || p.OwnershipVersion != 0 {
			return heldPolicy()
		}
	case model.PlanReplacement:
		if !emptyForm(p) {
			return heldPolicy()
		}
	default:
		return model.ErrInvalid
	}
	if len(p.Outputs) != 1 || len(p.Sources) != 1 {
		return model.ErrInvalid
	}
	return nil
}

// staticBoundsTx proves, inside the transaction, that this apply is the first installation of its
// window in a conversation that knows only this configuration, and that the source did not change
// since the first installation. Nothing is written.
func (s *Store) staticBoundsTx(ctx context.Context, c querier, p model.ApplyPlan, we model.WorkEpoch) error {
	src := p.Sources[0]
	rows, err := c.QueryContext(ctx, "SELECT config_id,work_key,epoch FROM extraction_window_install WHERE space_id=? AND principal=? AND conversation_id=?",
		p.SpaceID, p.Principal, src.ConversationID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cfg, wk string
		var ep int64
		if err := rows.Scan(&cfg, &wk, &ep); err != nil {
			return err
		}
		if cfg != p.ConfigID {
			return heldPolicy() // an installation under another configuration, whatever its windows
		}
		if wk == we.WorkKey && (ep != we.Epoch || p.Kind == model.PlanReplacement) {
			return heldPolicy() // a second installation of the same window
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var first string
	err = c.QueryRowContext(ctx, "SELECT first_source_digest FROM extraction_lineage WHERE space_id=? AND principal=? AND conversation_id=?",
		p.SpaceID, p.Principal, src.ConversationID).Scan(&first)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case first != src.SourceDigest:
		return heldPolicy()
	}
	return nil
}

// ---------------------------------------------------------------- units of the stored mapping

func sameMembers(a, b []model.PlanMember) bool {
	ca := model.ApplyPlan{Members: a}.Canonical().Members
	cb := model.ApplyPlan{Members: b}.Canonical().Members
	x, _ := json.Marshal(ca)
	y, _ := json.Marshal(cb)
	return bytes.Equal(x, y)
}

// storedUnitsTx reads the stored mapping of the selected output (authorized, AND deps, not
// deleted) and lays out its units.
func (s *Store) storedUnitsTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch, outputSHA string) ([]model.ApplyUnit, error) {
	m, ok, err := loadMappingRow(ctx, c, we, outputSHA, "")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, reasoned(model.ErrConflict, model.ReasonRequestConflict) // nothing mapped for this output
	}
	if m.Outcome == "all_rejected" {
		return nil, reasoned(model.ErrConflict, model.ReasonAllItemsRejected)
	}
	body, err := s.readArtifactTx(ctx, c, auth, m.BodySHA256, model.EpochRoot(we))
	if err != nil {
		return nil, err
	}
	mb, err := storedMappingBody(body)
	if err != nil {
		return nil, err
	}
	if mb.Outcome != m.Outcome {
		return nil, model.ErrConflict
	}
	us, err := model.LayoutUnits(we, outputSHA, mb)
	if err != nil {
		return nil, reasoned(model.ErrConflict, model.ReasonRequestConflict)
	}
	return us, nil
}

// jobPolicyTx requires the pinned configuration of the job to carry an ApplyPolicy this
// implementation supports. The pinned config_json is read, never an external config.
func jobPolicyTx(ctx context.Context, c querier, jobID string) error {
	var cfgJSON string
	if err := c.QueryRowContext(ctx, "SELECT config_json FROM extraction_jobs WHERE id=?", jobID).Scan(&cfgJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return err
	}
	var cfg model.ExtractionConfig
	if json.Unmarshal([]byte(cfgJSON), &cfg) != nil || cfg.ApplyPolicy != model.ApplyPolicyVersion {
		return heldPolicy()
	}
	return nil
}

// applyJobTx proves, in the caller's transaction, that the job exists, is the caller's, matches
// the configuration of the work and that the work belongs to the job (a task row, registered by
// EnsureWork) and to its scope. It writes nothing.
func (s *Store) applyJobTx(ctx context.Context, c querier, auth model.Auth, jobID, workKey string) (jobRow, workRow, error) {
	job, err := s.authJob(ctx, c, auth, jobID, true)
	if err != nil {
		return job, workRow{}, err
	}
	work, err := loadWork(ctx, c, workKey)
	if err != nil {
		return job, work, err
	}
	if work.Principal != job.Principal || work.Space != job.Space {
		return job, work, model.ErrDenied
	}
	if work.ConfigID != job.ConfigID {
		return job, work, reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if ok, err := taskExists(ctx, c, job.ID, workKey); err != nil {
		return job, work, err
	} else if !ok {
		return job, work, model.ErrDenied
	}
	var scopeJSON string
	if err := c.QueryRowContext(ctx, "SELECT scope_json FROM extraction_jobs WHERE id=?", job.ID).Scan(&scopeJSON); err != nil {
		return job, work, err
	}
	var scope []string
	if json.Unmarshal([]byte(scopeJSON), &scope) != nil {
		return job, work, model.ErrConflict
	}
	if len(scope) > 0 {
		in := false
		for _, sc := range scope {
			if sc == work.Conversation {
				in = true
			}
		}
		if !in {
			return job, work, model.ErrDenied
		}
	}
	return job, work, nil
}

// VerifyApplyJob is the read-only job check of a window before any unit is driven.
func (s *Store) VerifyApplyJob(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch) error {
	if err := we.Validate(); err != nil {
		return err
	}
	return s.snapshot(ctx, func(c querier) error {
		_, _, err := s.applyJobTx(ctx, c, auth, jobID, we.WorkKey)
		return err
	})
}

// checkLayoutTx requires the persisted unit rows of the window to equal the authoritative layout
// of the stored mapping exactly. A missing row is never read as "already done".
func (s *Store) checkLayoutTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch, outputSHA string) error {
	us, err := s.storedUnitsTx(ctx, c, auth, we, outputSHA)
	if err != nil {
		return err
	}
	rows, err := c.QueryContext(ctx, "SELECT unit_ix,unit_id,output_sha FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var ix int
		var id, sha string
		if err := rows.Scan(&ix, &id, &sha); err != nil {
			return err
		}
		if i >= len(us) || us[i].Ix != ix || us[i].UnitID != id || sha != outputSHA {
			return partial()
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(us) {
		return partial()
	}
	return nil
}

// ---------------------------------------------------------------- RecordApplyIntent (D1)

func (s *Store) RecordApplyIntent(ctx context.Context, auth model.Auth, in model.ApplyIntent) (model.ApplyRecord, error) {
	var zero model.ApplyRecord
	if auth.Principal != in.Plan.Principal {
		return zero, model.ErrDenied
	}
	if err := in.Plan.Validate(); err != nil {
		return zero, err
	}
	p := in.Plan.Canonical()
	if err := in.Guard.CheckCompatible(p); err != nil {
		return zero, err
	}
	if err := staticShape(p); err != nil {
		return zero, err
	}
	if err := model.CheckWorkFences(in.WorkFences, p.Outputs); err != nil {
		return zero, err
	}
	applyID := model.ApplyID(p)
	var out model.ApplyRecord
	err := s.txn(ctx, "apply_intent", func(c querier) error {
		job, work, err := s.applyJobTx(ctx, c, auth, in.JobID, p.Outputs[0].WorkKey)
		if err != nil {
			return err
		}
		if job.Space != p.SpaceID {
			return model.ErrDenied
		}
		if job.ConfigID != p.ConfigID {
			return reasoned(model.ErrConflict, model.ReasonConfigMismatch)
		}
		if err := jobPolicyTx(ctx, c, job.ID); err != nil {
			return err
		}
		if ex, err := loadApplyRow(ctx, c, applyID); err == nil {
			if ex.Principal != auth.Principal {
				return model.ErrDenied
			}
			if ex.GuardSHA != in.Guard.SHA256() {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict) // the intent is immutable
			}
			out, err = ex.record()
			return err
		} else if !errors.Is(err, model.ErrNotFound) {
			return err
		}
		o := p.Outputs[0]
		we := model.WorkEpoch{WorkKey: o.WorkKey, Epoch: o.Epoch}
		if work.Principal != job.Principal || work.Space != job.Space || work.ConfigID != p.ConfigID || work.Conversation != p.Sources[0].ConversationID {
			return model.ErrDenied
		}
		if o.Epoch != work.CurrentEpoch {
			return stale(model.ReasonSupersededEpoch)
		}
		ep, err := loadEpoch(ctx, c, o.WorkKey, o.Epoch)
		if err != nil {
			return err
		}
		if ep.SelectedSHA == "" || ep.SelectedSHA != o.OutputSHA256 {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict)
		}
		var stored model.JobGuard
		if json.Unmarshal([]byte(ep.GuardJSON), &stored) != nil || stored.SHA256() != in.Guard.Parts[0].SHA256() {
			return stale(model.ReasonGuardSetChanged)
		}
		if err := s.staticBoundsTx(ctx, c, p, we); err != nil {
			return err
		}
		us, err := s.storedUnitsTx(ctx, c, auth, we, o.OutputSHA256)
		if err != nil {
			return err
		}
		ix := -1
		for _, u := range us {
			if sameMembers(u.Members, p.Members) {
				ix = u.Ix
				break
			}
		}
		if ix < 0 {
			return reasoned(model.ErrConflict, model.ReasonRequestConflict) // not exactly one unit of the stored mapping
		}
		if err := planUnitsTx(ctx, c, we, o.OutputSHA256, us); err != nil {
			return err
		}
		var bound, ustate string
		if err := c.QueryRowContext(ctx, "SELECT apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? AND unit_ix=?", we.WorkKey, we.Epoch, ix).Scan(&bound, &ustate); err != nil {
			return err
		}
		if bound != "" {
			if ustate == "committed" {
				return reasoned(model.ErrConflict, model.ReasonRequestConflict)
			}
			return reasoned(model.ErrConflict, model.ReasonHeldInstallationIncomplete)
		}
		planBytes := p.CanonicalJSON()
		blob := model.ArtifactBlob{SHA256: shaHex(planBytes), SpaceID: p.SpaceID, Principal: p.Principal, Kind: artifactApplyPlan, Body: planBytes}
		guardJSON, _ := json.Marshal(in.Guard)
		fences := append([]model.WorkFence(nil), in.WorkFences...)
		fencesJSON, _ := json.Marshal(fences)
		if _, err := c.ExecContext(ctx, `INSERT INTO extraction_applies(apply_id,space_id,principal,job_id,kind,plan_sha,plan_artifact,guard_sha,set_guard_sha,guard_json,work_fences_json,work_fences_sha,state,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, applyID, p.SpaceID, p.Principal, job.ID, p.Kind, p.SHA256(), blob.SHA256, in.Guard.SHA256(), in.Guard.Set.SHA256(),
			string(guardJSON), string(fencesJSON), model.WorkFencesSHA256(fences), model.ApplyIntended, ts(time.Now())); err != nil {
			return err
		}
		if err := s.putPlanArtifactTx(ctx, c, auth, blob, model.ArtifactRoot{Kind: "apply", ID: applyID}); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE extraction_window_units SET apply_id=? WHERE work_key=? AND epoch=? AND unit_ix=? AND apply_id=''", applyID, we.WorkKey, we.Epoch, ix); err != nil {
			return err
		}
		row, err := loadApplyRow(ctx, c, applyID)
		if err != nil {
			return err
		}
		out, err = row.record()
		return err
	})
	if err != nil {
		return zero, err
	}
	return out, nil
}

// planUnitsTx writes the unit layout of a window once; later calls must find the same layout.
func planUnitsTx(ctx context.Context, c querier, we model.WorkEpoch, outputSHA string, us []model.ApplyUnit) error {
	rows, err := c.QueryContext(ctx, "SELECT unit_ix,unit_id,output_sha FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
	if err != nil {
		return err
	}
	var have []model.ApplyUnit
	for rows.Next() {
		var u model.ApplyUnit
		var sha string
		if err := rows.Scan(&u.Ix, &u.UnitID, &sha); err != nil {
			rows.Close()
			return err
		}
		if sha != outputSHA {
			rows.Close()
			return model.ErrConflict
		}
		have = append(have, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(have) == 0 {
		for _, u := range us {
			if _, err := c.ExecContext(ctx, "INSERT INTO extraction_window_units(work_key,epoch,output_sha,unit_ix,unit_id,apply_id,state) VALUES(?,?,?,?,?,'','planned')",
				we.WorkKey, we.Epoch, outputSHA, u.Ix, u.UnitID); err != nil {
				return err
			}
		}
		return nil
	}
	if len(have) != len(us) {
		return model.ErrConflict
	}
	for i := range us {
		if have[i].Ix != us[i].Ix || have[i].UnitID != us[i].UnitID {
			return model.ErrConflict
		}
	}
	return nil
}

// putPlanArtifactTx stores the apply_plan artifact under its apply root. Its dependency closure
// is the union of the guard closures of all plan outputs, recomputed here: a caller can neither
// narrow nor widen it.
func (s *Store) putPlanArtifactTx(ctx context.Context, c querier, auth model.Auth, b model.ArtifactBlob, root model.ArtifactRoot) error {
	if !isHex64(b.SHA256) || shaHex(b.Body) != b.SHA256 || b.Kind != artifactApplyPlan || root.Kind != "apply" {
		return model.ErrInvalid
	}
	var p model.ApplyPlan
	if json.Unmarshal(b.Body, &p) != nil || model.ApplyID(p) != root.ID || p.SpaceID != b.SpaceID || p.Principal != b.Principal {
		return model.ErrInvalid
	}
	if b.Principal != auth.Principal {
		return model.ErrDenied
	}
	if err := s.authorizeSpace(ctx, auth, b.SpaceID, true, b.SHA256); err != nil {
		return err
	}
	var ids []string
	for _, o := range p.Outputs {
		ep, err := loadEpoch(ctx, c, o.WorkKey, o.Epoch)
		if err != nil {
			return err
		}
		if ep.GuardJSON == "" {
			return model.ErrConflict
		}
		cl, err := guardClosure(ep.GuardJSON)
		if err != nil {
			return err
		}
		ids = append(ids, cl...)
	}
	ids = sortedUnique(ids)
	b.SourceDeps = nil
	for _, id := range ids {
		b.SourceDeps = append(b.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: id})
	}
	if err := s.checkDepEventsTx(ctx, c, auth, b.SpaceID, ids); err != nil {
		return err
	}
	return insertArtifactTx(ctx, c, b, root)
}

// ---------------------------------------------------------------- ClaimApply (D4)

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

// ---------------------------------------------------------------- RecordApplyOutcome (R2)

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

// ---------------------------------------------------------------- ApplyGuarded (D4)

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

// replayApplyTx verifies a committed apply against its receipts and ownership rows and returns
// the stored receipts. It never writes and never fills a gap.
func (s *Store) replayApplyTx(ctx context.Context, c querier, auth model.Auth, r applyRow, p model.ApplyPlan) (model.GuardedApplyResult, error) {
	var zero model.GuardedApplyResult
	cp := p.Canonical()
	if len(p.Outputs) != 1 {
		return zero, partial()
	}
	we := model.WorkEpoch{WorkKey: p.Outputs[0].WorkKey, Epoch: p.Outputs[0].Epoch}
	var unitApply, unitState string
	if err := c.QueryRowContext(ctx, "SELECT apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? AND apply_id=?", we.WorkKey, we.Epoch, r.ID).Scan(&unitApply, &unitState); err != nil || unitState != "committed" {
		return zero, partial()
	}
	var installs int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&installs); err != nil {
		return zero, err
	}
	if installs != 1 {
		return zero, partial()
	}
	if err := installConsistentTx(ctx, c, we, len(cp.Members) == 0); err != nil {
		return zero, err
	}
	if len(cp.Members) == 0 {
		if r.Outcome != model.OutcomeEmptyApplied {
			return zero, partial()
		}
		return model.GuardedApplyResult{Outcome: r.Outcome, Replayed: true}, nil
	}
	if r.Outcome != model.OutcomeApplied {
		return zero, partial()
	}
	ws, err := p.Materialize()
	if err != nil {
		return zero, err
	}
	refs := map[model.MemberKey]model.MemoryRef{}
	var receipts []model.MemberReceipt
	for i, m := range cp.Members {
		w := ws[i]
		if _, _, _, _, err := replayLookup(ctx, c, auth.Principal, w.RequestID); errors.Is(err, sql.ErrNoRows) {
			return zero, partial()
		} else if err != nil {
			return zero, err
		}
		for _, k := range m.SupersedesKeys {
			w.Supersedes = append(w.Supersedes, refs[k])
		}
		br, err := s.rememberTx(ctx, c, auth, w, rememberOpts{})
		if err != nil {
			if errors.Is(err, model.ErrConflict) && model.ReasonOf(err) == "" {
				return zero, partial() // digest differs: a damaged linkage
			}
			return zero, err
		}
		var id string
		var rev int64
		if err := c.QueryRowContext(ctx, "SELECT ref_id,ref_revision FROM extraction_owned WHERE apply_id=? AND member_unique=?", r.ID, memberUnique(m.Key)).Scan(&id, &rev); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return zero, partial()
			}
			return zero, err
		}
		if id != br.Ref.ID || rev != br.Ref.Revision {
			return zero, partial()
		}
		refs[m.Key] = br.Ref
		receipts = append(receipts, model.MemberReceipt{Key: m.Key, BeliefReceipt: br})
	}
	return model.GuardedApplyResult{Receipts: receipts, Outcome: r.Outcome, Replayed: true}, nil
}

// installConsistentTx checks marker, unit and installation rows of one window against each
// other. It only detects; it never repairs. A complete installation needs every unit committed
// and active/applied|empty_applied by the owned rows; otherwise it must be empty and incomplete.
func installConsistentTx(ctx context.Context, c querier, we model.WorkEpoch, emptyUnit bool) error {
	var total, committed int
	if err := c.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(state='committed'),0) FROM extraction_window_units WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&total, &committed); err != nil {
		return err
	}
	// reverse linkage: every apply that owns members of this window has its committed unit row
	var orphan int
	if err := c.QueryRowContext(ctx, `SELECT count(DISTINCT o.apply_id) FROM extraction_owned o WHERE o.work_key=? AND o.epoch=?
 AND NOT EXISTS(SELECT 1 FROM extraction_window_units u WHERE u.work_key=o.work_key AND u.epoch=o.epoch AND u.apply_id=o.apply_id AND u.state='committed')`, we.WorkKey, we.Epoch).Scan(&orphan); err != nil {
		return err
	}
	if orphan != 0 {
		return partial()
	}
	var owned int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM extraction_owned WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&owned); err != nil {
		return err
	}
	var install, outcome string
	var complete int
	if err := c.QueryRowContext(ctx, "SELECT install,outcome,complete FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&install, &outcome, &complete); err != nil {
		return err
	}
	if emptyUnit && total != 1 {
		return partial()
	}
	if total == 0 || committed == 0 {
		return partial()
	}
	if committed == total {
		want := model.OutcomeApplied
		if owned == 0 {
			want = model.OutcomeEmptyApplied
		}
		if complete != 1 || install != model.InstallActive || outcome != want {
			return partial()
		}
		return nil
	}
	if complete != 0 || install != "" || outcome != "" {
		return partial()
	}
	return nil
}

// ---------------------------------------------------------------- reads

func (s *Store) LoadApply(ctx context.Context, auth model.Auth, applyID string) (model.ApplyRecord, model.ApplyPlan, error) {
	var rec model.ApplyRecord
	var plan model.ApplyPlan
	var planErr error
	err := s.snapshot(ctx, func(c querier) error {
		r, err := s.authApply(ctx, c, auth, applyID, false)
		if err != nil {
			return err
		}
		if rec, err = r.record(); err != nil {
			return err
		}
		plan, planErr = s.readPlanTx(ctx, c, auth, r)
		if errors.Is(planErr, model.ErrDeleted) {
			return nil // the hash-only record stays
		}
		return planErr
	})
	if err != nil {
		return model.ApplyRecord{}, model.ApplyPlan{}, err
	}
	if planErr != nil {
		return rec, model.ApplyPlan{}, planErr
	}
	return rec, plan, nil
}

func (s *Store) LoadWindowInstall(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error) {
	if err := we.Validate(); err != nil {
		return model.WindowInstall{}, err
	}
	var out model.WindowInstall
	err := s.snapshot(ctx, func(c querier) error {
		var err error
		out, err = s.installViewTx(ctx, c, auth, we)
		return err
	})
	if err != nil {
		return model.WindowInstall{}, err
	}
	return out, nil
}

// installViewTx is LoadWindowInstall inside the caller's transaction.
func (s *Store) installViewTx(ctx context.Context, c querier, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error) {
	out := model.WindowInstall{WorkEpoch: we}
	err := func() error {
		work, err := loadWork(ctx, c, we.WorkKey)
		if errors.Is(err, model.ErrNotFound) {
			return missingFor(auth)
		}
		if err != nil {
			return err
		}
		if work.Principal != auth.Principal {
			return model.ErrDenied
		}
		if err := s.authorizeSpace(ctx, auth, work.Space, false, we.WorkKey); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, "SELECT unit_ix,apply_id,state FROM extraction_window_units WHERE work_key=? AND epoch=? ORDER BY unit_ix", we.WorkKey, we.Epoch)
		if err != nil {
			return err
		}
		allCommitted := true
		for rows.Next() {
			var u model.UnitState
			if err := rows.Scan(&u.Ix, &u.ApplyID, &u.State); err != nil {
				rows.Close()
				return err
			}
			if u.State != "committed" {
				allCommitted = false
			}
			out.Units = append(out.Units, u)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var install, outcome string
		var complete int
		err = c.QueryRowContext(ctx, "SELECT install,outcome,complete FROM extraction_window_install WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch).Scan(&install, &outcome, &complete)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.Complete = complete == 1 && allCommitted && len(out.Units) > 0
		if out.Complete {
			out.Install, out.Outcome = install, outcome
		}
		return nil
	}()
	if err != nil {
		return model.WindowInstall{}, err
	}
	sort.Slice(out.Units, func(i, j int) bool { return out.Units[i].Ix < out.Units[j].Ix })
	return out, nil
}
