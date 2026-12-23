package morpheus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/YegorMy/minerva/model"
)

// Defaults.
const (
	defaultLeaseTTL    = 60 * time.Second
	defaultBound       = 15 * time.Second
	defaultCallTimeout = 600 * time.Second
	defaultMaxAttempts = 5
	defaultBackoff     = 50 * time.Millisecond
)

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// Executor drives windows. It is safe for concurrent use. The Auth is bound immutably and passed
// to every store call; the store rechecks it each time.
type Executor struct {
	auth  model.Auth
	st    Store
	gen   Generator
	ps    PriceSeam
	clock Clock
	cfg   Config
	tmpl  *RequestTemplate

	mu       sync.Mutex
	fences   map[string]model.ProcessingFence // job -> fence of the lease this executor holds
	jobs     map[string]*session              // job -> long-lived job session (StartJob), shared by its windows
	inflight map[string]bool                  // work keys being driven by this executor
}

// New binds the Auth immutably. gen, ps and cfg.Template may be nil: such an Executor can
// Resume and Finalize but RunWindow refuses with unsupported_mode before admission.
func New(auth model.Auth, st Store, gen Generator, ps PriceSeam, clock Clock, c Config) (*Executor, error) {
	if auth.Principal == "" {
		return nil, fmt.Errorf("morpheus: an authenticated principal is required: %w", model.ErrInvalid)
	}
	if st == nil {
		return nil, fmt.Errorf("morpheus: a store is required: %w", model.ErrInvalid)
	}
	if c.Owner == "" {
		return nil, fmt.Errorf("morpheus: an owner name is required: %w", model.ErrInvalid)
	}
	if c.LeaseTTL <= 0 {
		c.LeaseTTL = defaultLeaseTTL
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = c.LeaseTTL / 3
	}
	if c.CallTimeout < 0 {
		return nil, fmt.Errorf("morpheus: the call timeout must be positive: %w", model.ErrInvalid)
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = defaultCallTimeout
	}
	if c.Cleanup.Bound <= 0 {
		c.Cleanup.Bound = defaultBound
	}
	if c.Cleanup.MaxAttempts <= 0 {
		c.Cleanup.MaxAttempts = defaultMaxAttempts
	}
	if c.Cleanup.Backoff <= 0 {
		c.Cleanup.Backoff = defaultBackoff
	}
	if clock == nil {
		clock = systemClock{}
	}
	e := &Executor{auth: auth, st: st, gen: gen, ps: ps, clock: clock, cfg: c, fences: map[string]model.ProcessingFence{}, jobs: map[string]*session{}, inflight: map[string]bool{}}
	if c.Template != nil {
		t := *c.Template
		t.Schema = append([]byte(nil), c.Template.Schema...)
		e.tmpl = &t
		e.cfg.Template = nil
	}
	return e, nil
}

func refusal(class error, reason model.ReasonCode) (RunResult, error) {
	return RunResult{Disposition: DispRefused, Reason: reason}, model.Reasoned(class, reason)
}

func refusedBy(err error, reason model.ReasonCode) (RunResult, error) {
	if reason == "" {
		reason = model.ReasonOf(err)
	}
	return RunResult{Disposition: DispRefused, Reason: reason}, err
}

func isBusy(err error) bool {
	if !errors.Is(err, model.ErrConflict) {
		return false
	}
	r := model.ReasonOf(err)
	return r == model.ReasonClaimHeld || r == model.ReasonLeaseLost
}

func isFenceLoss(err error) bool {
	r := model.ReasonOf(err)
	return r == model.ReasonLeaseLost || r == model.ReasonFenceLost
}

func (e *Executor) claimWork(workKey string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inflight[workKey] {
		return false
	}
	e.inflight[workKey] = true
	return true
}

func (e *Executor) releaseWork(workKey string) {
	e.mu.Lock()
	delete(e.inflight, workKey)
	e.mu.Unlock()
}

// cleanupCtx survives cancellation of ctx and is bounded.
func (e *Executor) cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), e.cfg.Cleanup.Bound)
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// dispositionOf: terminal outcomes are done; unknown and any non-terminal state need recovery
// or a Resume, never a claim of completion.
func dispositionOf(o model.WindowOutcome) Disposition {
	switch o.Class {
	case model.OutcomeEmpty, model.OutcomeAllRejected, model.OutcomePartial, model.OutcomeMapped, model.OutcomeStale, model.OutcomeDenied, model.OutcomeUnavailable,
		model.OutcomeFailed, model.OutcomeCancelled, model.OutcomeSchemaInvalid:
		return DispDone
	}
	return DispNeedsRecover
}
