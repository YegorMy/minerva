package storage

import (
	"context"
	"time"

	"aluna/minerva/model"
)

// AcceptOutcome reports what AcceptAttemptResult did with a result. Spend is always accounted
// exactly once (idempotent per ledger, attempt, kind); Accepted is true only when the result
// was published as the current accepted output of its epoch.
type AcceptOutcome struct {
	Accepted    bool
	Disposition model.ReasonCode // "" | late_unselected | discarded_duplicate
	Replayed    bool
}

// EpochDetail is the recovery view of one epoch.
type EpochDetail struct {
	Epoch             int64
	State             string
	ClaimSeq          int64
	GuardSHA256       string
	SelectedAttemptID string
	SelectedOutputSHA string
	Attempts          []model.AttemptRecord
}

// WorkDetail is what LoadWork returns: the work shell, its epochs and attempts (RFC-014 P2.1
// decisions §2). It is a read model, not a workflow framework.
type WorkDetail struct {
	Work   model.WorkRecord
	Epochs []EpochDetail
}

// JobsStore is the P2.1 subset of ExtractionStore plus the narrow recovery methods of the
// decisions note. It deliberately has no apply, installation or lineage method: those are P2.3
// and committed/empty_applied markers can only be written by a guarded apply transaction.
type JobsStore interface {
	CreateJob(ctx context.Context, auth model.Auth, spec model.JobSpec) (model.JobRecord, error)
	AcquireLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) error
	// LoadJob is the authorized read of a job shell (Config, Scope, LedgerID, PriceTableID, Budget). It carries no lease term and no owner.
	LoadJob(ctx context.Context, auth model.Auth, jobID string) (model.JobRecord, error)
	// AcquireProcessingLease takes a free or expired lease with a new term (lease_term+1); a live lease of any
	// owner, including the same owner string, is ErrConflict (no silent renew).
	AcquireProcessingLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) (model.ProcessingFence, error)
	// RenewLease extends only a live lease whose term equals the fence; otherwise lease_lost, never resurrected.
	RenewLease(ctx context.Context, auth model.Auth, fence model.ProcessingFence, ttl time.Duration) error
	// AdmitAndClaimFenced: one tx = job live + owner + fence.LeaseTerm equals the job's term, then AdmitAndClaim.
	// A stale term is fence_lost with no attempt, reserve or claim.
	AdmitAndClaimFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, req model.AdmitRequest) (model.Claim, error)
	// QueueAttempt keeps an admitted asynchronous attempt and its reserve pending across lease
	// expiry/reopen. It requires the current processing fence and dispatch token. Recovery does
	// not classify queued attempts as unknown; a new paid attempt remains blocked. Finish/Accept
	// of the original claim settles it once. The prepared request must already be durable.
	QueueAttempt(ctx context.Context, auth model.Auth, fence model.ProcessingFence, attemptID string, token model.ClaimToken) error
	// ReclaimAcceptedFenced: the same fence check, then ReclaimAccepted. A stale term is fence_lost, no token.
	ReclaimAcceptedFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, we model.WorkEpoch) (model.ClaimToken, error)
	RecordObserved(ctx context.Context, auth model.Auth, m model.SourceManifest, seq int64) (model.ConversationProgress, error)
	MarkSourceStatus(ctx context.Context, auth model.Auth, space, conversationID string, st model.ReadStatus, reason model.ReasonCode, observedSeq int64) error
	EnsureWork(ctx context.Context, auth model.Auth, jobID string, w model.WorkSpec) (model.WorkRecord, bool, error)
	AdmitAndClaim(ctx context.Context, auth model.Auth, jobID string, req model.AdmitRequest) (model.Claim, error)
	// AcceptAttemptResult is the durable "result accepted" step: one transaction checks the fence,
	// stores the body content-addressed (ok only), settles the attempt and the ledger.
	// Selection never happens here.
	AcceptAttemptResult(ctx context.Context, auth model.Auth, res model.AttemptResult, payload []byte, fence model.ClaimToken) (AcceptOutcome, error)
	// FinishAttempt is the accounting-only form for failed, cancelled and unknown results; an ok
	// result needs a payload and goes through AcceptAttemptResult.
	FinishAttempt(ctx context.Context, auth model.Auth, res model.AttemptResult, fence model.ClaimToken) error
	SelectOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch, attemptID, outputSHA string, fence model.ClaimToken) (bool, error)
	// ReclaimAccepted CAS-reclaims processing of an already accepted, unselected result after the
	// previous claim holder's lease expired. No provider attempt, reserve, epoch or guard.
	ReclaimAccepted(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch) (model.ClaimToken, error)
	// ReleaseAccepted is the live holder's explicit rejection of its accepted, unselected result (current
	// fence required): the result stops being accepted and the claim is cleared, so a bounded retry or NewEpoch may follow.
	ReleaseAccepted(ctx context.Context, auth model.Auth, jobID string, we model.WorkEpoch, fence model.ClaimToken) error
	NewEpoch(ctx context.Context, auth model.Auth, workKey string, reason model.ReasonCode, seedOutputSHA string) (model.WorkEpoch, error)
	PutArtifact(ctx context.Context, auth model.Auth, blob model.ArtifactBlob, root model.ArtifactRoot) error
	ReadArtifact(ctx context.Context, auth model.Auth, sha256 string, root model.ArtifactRoot) ([]byte, error)
	Progress(ctx context.Context, auth model.Auth, space, conversationID string) (model.ConversationProgress, error)
	LoadSelectedOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.SelectedOutput, error)
	LedgerTotals(ctx context.Context, auth model.Auth, ledgerID string) (model.LedgerTotals, error)
	ReconcileLedger(ctx context.Context, auth model.Auth, req model.ReconcileRequest) (model.ReconcileResult, error)
	// recovery getters
	LoadWork(ctx context.Context, auth model.Auth, workKey string) (WorkDetail, error)
	ListUnfinished(ctx context.Context, auth model.Auth, jobID string) ([]string, error)
	// RecoverExpired turns attempts whose claim holder's lease has expired into explicit unknown.
	RecoverExpired(ctx context.Context, auth model.Auth) (int, error)
}
