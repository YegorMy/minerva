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
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/storage"
)

var _ storage.ApplyStore = (*Store)(nil)

// storedMappingBody decodes the stored mapping body strictly (model.DecodeMappingBody): version,
// shape and the Members/Dispositions/Outcome consistency are enforced there.
func storedMappingBody(raw []byte) (model.MappingBody, error) {
	b, err := model.DecodeMappingBody(raw)
	if err != nil {
		return b, reasoned(model.ErrConflict, model.ReasonRequestConflict)
	}
	return b, nil
}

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
