// Package morpheus is the Minerva extraction Executor (RFC-014 P2.2b-b2): it drives one window
// through source -> segment -> capture -> admission -> exactly one Generator call -> accepted
// result -> validation -> selection -> mapping, or resumes the same window from durable state
// alone. It sits above storage and calls models only through the Generator seam. It imports
// neither SQLite nor any apply path; its Store is a narrow interface.
package morpheus

import (
	"context"
	"errors"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/runner"
	"aluna/minerva/storage"
)

// Store is the narrow view of storage the Executor really calls. It deliberately has no
// ReconcileLedger, no apply or install method and no legacy unfenced AdmitAndClaim /
// ReclaimAccepted / AcquireLease.
type Store interface {
	LoadJob(ctx context.Context, auth model.Auth, jobID string) (model.JobRecord, error)
	AcquireProcessingLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) (model.ProcessingFence, error)
	RenewLease(ctx context.Context, auth model.Auth, fence model.ProcessingFence, ttl time.Duration) error
	LoadWork(ctx context.Context, auth model.Auth, workKey string) (storage.WorkDetail, error)
	LoadCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowCapture, error)
	CaptureWindow(ctx context.Context, auth model.Auth, jobID string, c model.WindowCapture) (model.CaptureRef, error)
	ReadObservation(ctx context.Context, auth model.Auth, space, conversationID string) (model.Observation, error)
	ReadSlice(ctx context.Context, auth model.Auth, s model.WindowSlice) ([]byte, error)
	AdmitAndClaimFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, req model.AdmitRequest) (model.Claim, error)
	AcceptAttemptResult(ctx context.Context, auth model.Auth, res model.AttemptResult, payload []byte, fence model.ClaimToken) (storage.AcceptOutcome, error)
	FinishAttempt(ctx context.Context, auth model.Auth, res model.AttemptResult, fence model.ClaimToken) error
	SelectOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch, attemptID, outputSHA string, fence model.ClaimToken) (bool, error)
	ReclaimAcceptedFenced(ctx context.Context, auth model.Auth, fence model.ProcessingFence, we model.WorkEpoch) (model.ClaimToken, error)
	LoadSelectedOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.SelectedOutput, error)
	ReadArtifact(ctx context.Context, auth model.Auth, sha256 string, root model.ArtifactRoot) ([]byte, error)
	RejectAccepted(ctx context.Context, auth model.Auth, rec model.SchemaInvalid, fence model.ProcessingFence) error
	RecordMapping(ctx context.Context, auth model.Auth, rec model.MappingRecord, body []byte, fence model.ProcessingFence) error
	LoadOutcome(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowOutcome, error)
}

// Generator is the Runner seam: the one call site of runner.Run.
type Generator interface {
	Profile() runner.Profile
	Run(ctx context.Context, req runner.Request) (runner.Result, error)
}

type backendGenerator struct{ b runner.Backend }

func (g backendGenerator) Profile() runner.Profile { return g.b.Profile() }
func (g backendGenerator) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	return runner.Run(ctx, g.b, req)
}

// BackendGenerator binds runner.Run to a Backend.
func BackendGenerator(b runner.Backend) Generator { return backendGenerator{b} }

// PriceSeam is the pinned price. Nothing here reads a current price service on resume.
type PriceSeam interface {
	PriceTableID() string
	// Reserve computes the metered reserve of one call; an error is budget_unknown.
	Reserve(p runner.Profile, req runner.Request) (pico int64, err error)
	// Cost prices measured usage; ok=false means unknown.
	Cost(p runner.Profile, u runner.Usage) (pico int64, ok bool)
}

// Clock is the time source of the Executor.
type Clock interface{ Now() time.Time }

// CleanupConfig bounds the accounting cleanup that runs on context.WithoutCancel.
type CleanupConfig struct {
	Bound       time.Duration // default 15s
	MaxAttempts int           // default 5
	Backoff     time.Duration // pause between attempts, default 50ms
}

// RetryFlag is the explicit paid-retry request; only RetryNone is supported in b.
type RetryFlag int

const (
	RetryNone RetryFlag = iota
	RetryExplicit
	RetryStale
)

// RequestTemplate is the immutable pinned part of a request: Input, TaskID and AttemptID are
// built by the Executor. Schema is copied in New.
type RequestTemplate struct {
	Instructions string
	Schema       []byte
	Limits       runner.Limits
}

// Config configures an Executor. Template may be nil (Resume and Finalize need none).
type Config struct {
	Owner     string
	LeaseTTL  time.Duration // default 60s
	Heartbeat time.Duration // default LeaseTTL/3
	Cleanup   CleanupConfig
	Explicit  RetryFlag
	Template  *RequestTemplate
}

// Disposition says what a call did.
type Disposition string

const (
	DispDone         Disposition = "done"          // a durable outcome is returned
	DispBusy         Disposition = "busy"          // another live holder; no model call
	DispRefused      Disposition = "refused"       // refusal; the error carries the reason
	DispNeedsRecover Disposition = "needs_recover" // unknown or unconfirmed; no re-dispatch
)

// RunResult is the result of RunWindow, Resume and Finalize. Refused always comes with a
// non-nil error carrying Reason.
type RunResult struct {
	Disposition Disposition
	Outcome     model.WindowOutcome
	Pending     *model.PendingFinalize // acceptance unconfirmed (reason finalize_unconfirmed)
	Reason      model.ReasonCode
}

// Executor drives windows. It is safe for concurrent use.
type Executor struct{}

var errStub = errors.New("morpheus: not implemented")

// New binds the Auth immutably. gen, ps and cfg.Template may be nil: such an Executor can
// Resume and Finalize but RunWindow refuses with unsupported_mode before admission.
func New(auth model.Auth, st Store, gen Generator, ps PriceSeam, clock Clock, c Config) (*Executor, error) {
	return nil, errStub
}

// RunWindow is the fresh path. See the package tests for the vector list.
func (e *Executor) RunWindow(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return RunResult{}, errStub
}

// Resume completes a window from durable state only: no Generator call, no recapture.
func (e *Executor) Resume(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return RunResult{}, errStub
}

// Finalize repeats the identical acceptance of an unconfirmed result, bounded, on a context
// that survives cancellation. It never dispatches and never reprices.
func (e *Executor) Finalize(ctx context.Context, p model.PendingFinalize) (RunResult, error) {
	return RunResult{}, errStub
}
