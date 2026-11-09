package storage

import (
	"context"
	"time"

	"aluna/minerva/model"
)

// ApplyStore is the P2.3a apply seam (static first installation and resume). It replaces the
// declared RecordApplyIntent/ClaimApply/RecordApplyOutcome/LoadApply of ExtractionStore and
// GuardedApplier. It speaks only model types; *sqlite.Store implements it.
type ApplyStore interface {
	// VerifyApplyJob (R4/R5): read-only. The job exists, belongs to the caller, matches the
	// configuration of the work and owns the work (EnsureWork) within its scope. It does not check the
	// executable ApplyPolicy (new intents and first commits do; committed replay is historical). Used before any unit of a window is driven, resume included.
	VerifyApplyJob(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch) error
	// RecordApplyIntent (D1): ONE transaction authorizes, runs Plan.Validate and
	// Guard.CheckCompatible, the static refusals (held_policy_disabled over the whole
	// conversation), checks that PlanOutput equals the stored selected output sha, that the
	// plan members are exactly one unit of the stored mapping and that Parts equal the epoch
	// guard, then writes the apply_plan artifact (AND deps), the immutable applies row (intended)
	// and, the first time per window, all window units as planned. The same input returns the
	// same record; refusals write nothing.
	RecordApplyIntent(ctx context.Context, auth model.Auth, in model.ApplyIntent) (model.ApplyRecord, error)
	// ClaimApply (D4): intended|commit_unknown with a free or expired lease gets claim_seq+1; a
	// live lease is ErrConflict; committed returns the current fence without a lease;
	// stale|rejected return the stored reason. It never touches plan, guard or ids.
	ClaimApply(ctx context.Context, auth model.Auth, applyID, owner string, ttl time.Duration) (model.ApplyFence, error)
	// ApplyGuarded (D4): ONE transaction. A committed marker is replayed (authorization,
	// deletion, receipts, digests; no fence, guard, lease or source check). Otherwise the fence
	// is checked (apply_fence_lost), the persisted guard is rechecked, members are written via
	// the shared rememberTx in plan order, and owned/unit/install/lineage/work state/memory
	// watermark/marker move together. Stale is a *model.StaleError with everything rolled back.
	ApplyGuarded(ctx context.Context, auth model.Auth, applyID string, fence model.ApplyFence) (model.GuardedApplyResult, error)
	// RecordApplyOutcome (R2): a non-commit outcome is a CAS on the live claim; applied and
	// empty_applied are verification of an existing marker only and never create one; a late
	// outcome never downgrades committed.
	RecordApplyOutcome(ctx context.Context, auth model.Auth, fence model.ApplyFence, o model.ApplyOutcome) error
	// LoadApply is an authorized read; after source deletion the hash-only record is returned
	// together with model.ErrDeleted and a zero plan.
	LoadApply(ctx context.Context, auth model.Auth, applyID string) (model.ApplyRecord, model.ApplyPlan, error)
	// LoadWindowInstall is an authorized read of the installation and unit states of a window;
	// Outcome is non-empty only when the window is Complete.
	LoadWindowInstall(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowInstall, error)
}
