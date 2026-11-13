package morpheus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"aluna/minerva/extraction"
	"aluna/minerva/extraction/segment"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	"aluna/minerva/storage"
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

// ------------------------------------------------------------------ errors and results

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

// ------------------------------------------------------------------ lease session

// session is one holding of the processing lease with a heartbeat. After a loss of the lease
// nothing may be published; accounting (Accept/Finish with the dispatch token) stays allowed.
type session struct {
	e      *Executor
	jobID  string
	fence  model.ProcessingFence
	lost   *atomic.Bool
	cancel context.CancelFunc
	done   chan struct{}
	shared bool // a window's view of the job session: close does not stop the heartbeat
}

// JobSession is the lifetime of one processing lease over a sequential run: acquired once,
// renewed by a continuous heartbeat (also between windows) and shared by every window the
// Executor drives for the job meanwhile. Close stops the heartbeat; the lease then expires.
type JobSession struct{ s *session }

// Lost reports that the lease was lost: nothing may be dispatched or published any more.
func (j *JobSession) Lost() bool { return j.s.lost.Load() }

// Close stops the heartbeat and detaches the session from the Executor.
func (j *JobSession) Close() {
	j.s.e.mu.Lock()
	if j.s.e.jobs[j.s.jobID] == j.s {
		delete(j.s.e.jobs, j.s.jobID)
	}
	j.s.e.mu.Unlock()
	j.s.close()
	if !j.s.lost.Load() { // hand the lease back: it expires at once instead of blocking the next run for a TTL
		cctx, cancel := j.s.e.cleanupCtx(context.Background())
		defer cancel()
		_ = j.s.e.st.RenewLease(cctx, j.s.e.auth, j.s.fence, time.Nanosecond)
	}
}

// StartJob takes the processing lease of jobID once and keeps it alive until Close. A live lease
// of another holder is the busy conflict of AcquireProcessingLease.
func (e *Executor) StartJob(ctx context.Context, jobID string) (*JobSession, error) {
	e.mu.Lock()
	if _, ok := e.jobs[jobID]; ok {
		e.mu.Unlock()
		return nil, model.Reasoned(model.ErrConflict, model.ReasonClaimHeld)
	}
	e.mu.Unlock()
	f, err := e.st.AcquireProcessingLease(ctx, e.auth, jobID, e.cfg.Owner, e.cfg.LeaseTTL)
	if err != nil {
		return nil, err
	}
	s := &session{e: e, jobID: jobID, fence: f, lost: new(atomic.Bool), done: make(chan struct{})}
	hctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.cancel = cancel
	e.mu.Lock()
	e.fences[jobID] = f
	e.jobs[jobID] = s
	e.mu.Unlock()
	go s.heartbeat(hctx)
	return s2j(s), nil
}

func s2j(s *session) *JobSession { return &JobSession{s: s} }

func (e *Executor) begin(ctx context.Context, jobID string) (*session, error) {
	e.mu.Lock()
	js := e.jobs[jobID]
	e.mu.Unlock()
	if js != nil { // the job session owns the lease and the heartbeat
		if js.lost.Load() {
			return nil, model.Reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		return &session{e: e, jobID: jobID, fence: js.fence, lost: js.lost, shared: true}, nil
	}
	e.mu.Lock()
	cached, ok := e.fences[jobID]
	e.mu.Unlock()
	var fence model.ProcessingFence
	if ok {
		err := e.st.RenewLease(ctx, e.auth, cached, e.cfg.LeaseTTL)
		switch {
		case err == nil:
			fence = cached
		case isFenceLoss(err):
			e.dropFence(jobID, cached)
		default:
			return nil, err
		}
	}
	if fence.LeaseTerm == 0 {
		f, err := e.st.AcquireProcessingLease(ctx, e.auth, jobID, e.cfg.Owner, e.cfg.LeaseTTL)
		if err != nil {
			return nil, err
		}
		fence = f
		e.mu.Lock()
		e.fences[jobID] = f
		e.mu.Unlock()
	}
	s := &session{e: e, jobID: jobID, fence: fence, lost: new(atomic.Bool), done: make(chan struct{})}
	hctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.cancel = cancel
	go s.heartbeat(hctx)
	return s, nil
}

func (e *Executor) dropFence(jobID string, f model.ProcessingFence) {
	e.mu.Lock()
	if e.fences[jobID] == f {
		delete(e.fences, jobID)
	}
	e.mu.Unlock()
}

func (s *session) heartbeat(ctx context.Context) {
	defer close(s.done)
	t := time.NewTicker(s.e.cfg.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.e.st.RenewLease(ctx, s.e.auth, s.fence, s.e.cfg.LeaseTTL); err != nil && isFenceLoss(err) {
				s.lost.Store(true)
				s.e.dropFence(s.jobID, s.fence)
				return
			}
		}
	}
}

func (s *session) close() {
	if s.shared {
		return
	}
	s.cancel()
	<-s.done
}

// check is the synchronous renewal before every publication step.
func (s *session) check(ctx context.Context) error {
	if s.lost.Load() {
		return model.Reasoned(model.ErrConflict, model.ReasonLeaseLost)
	}
	if err := s.e.st.RenewLease(ctx, s.e.auth, s.fence, s.e.cfg.LeaseTTL); err != nil {
		if isFenceLoss(err) {
			s.lost.Store(true)
			s.e.dropFence(s.jobID, s.fence)
			return model.Reasoned(model.ErrConflict, model.ReasonLeaseLost)
		}
		return err
	}
	return nil
}

// ------------------------------------------------------------------ entry points

func (e *Executor) unsupported() (RunResult, bool, error) {
	if e.cfg.Explicit != RetryNone {
		r, err := refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
		return r, true, err
	}
	if e.gen == nil || e.ps == nil || e.tmpl == nil {
		r, err := refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
		return r, true, err
	}
	return RunResult{}, false, nil
}

// RunWindow is the fresh path: one Generator call on the exact captured bytes, never a retry.
// A window that already has durable attempts is driven from that state instead (no dispatch).
func (e *Executor) RunWindow(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	if r, bad, err := e.unsupported(); bad {
		return r, err
	}
	if e.gen.Profile().Kind == "openai-batch" {
		return refusal(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	return e.drive(ctx, jobID, we, true, false)
}

// Resume completes a window from durable state only: no Generator call, no recapture.
func (e *Executor) Resume(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return e.drive(ctx, jobID, we, false, false)
}

// Only the opted-in Driver may repeat a transport-unknown call. The durable count
// and the pinned two-call budget rule out a third call across restarts.
func (e *Executor) retryUnknownTransport(ctx context.Context, jobID string, we model.WorkEpoch) (RunResult, error) {
	return e.drive(ctx, jobID, we, false, true)
}

// jobWork is everything loaded about the window before routing.
type jobWork struct {
	job      model.JobRecord
	work     model.WorkRecord
	attempts []model.AttemptRecord
	selected string
}

func (e *Executor) load(ctx context.Context, jobID string, we model.WorkEpoch) (jobWork, error) {
	if err := we.Validate(); err != nil {
		return jobWork{}, err
	}
	job, err := e.st.LoadJob(ctx, e.auth, jobID)
	if err != nil {
		return jobWork{}, err
	}
	wd, err := e.st.LoadWork(ctx, e.auth, we.WorkKey)
	if err != nil {
		return jobWork{}, err
	}
	if wd.Work.ConfigID != job.ConfigID {
		return jobWork{}, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if wd.Work.CurrentEpoch != we.Epoch {
		return jobWork{}, &model.StaleError{Reason: model.ReasonSupersededEpoch}
	}
	jw := jobWork{job: job, work: wd.Work}
	for _, ep := range wd.Epochs {
		if ep.Epoch == we.Epoch {
			jw.attempts, jw.selected = ep.Attempts, ep.SelectedAttemptID
		}
	}
	return jw, nil
}

func (e *Executor) drive(ctx context.Context, jobID string, we model.WorkEpoch, fresh, retry bool) (RunResult, error) {
	if !e.claimWork(we.WorkKey) {
		return RunResult{Disposition: DispBusy}, nil
	}
	defer e.releaseWork(we.WorkKey)
	jw, err := e.load(ctx, jobID, we)
	if err != nil {
		return refusedBy(err, "")
	}
	if len(jw.attempts) == 0 && jw.selected == "" {
		if !fresh {
			return refusedBy(fmt.Errorf("morpheus: nothing durable to resume: %w", model.ErrNotFound), "")
		}
		return e.fresh(ctx, jw, we)
	}
	if retry && jw.selected == "" && jw.job.Budget.Mode == model.BudgetMetered && jw.job.Budget.MaxCallsPerWork == 2 && len(jw.attempts) == 1 {
		a := jw.attempts[0]
		if a.JobID == jobID && a.N == 1 && a.Status == "unknown" && a.ErrorCode == string(runner.CodeTransport) {
			if r, bad, err := e.unsupported(); bad {
				return r, err
			}
			return e.fresh(ctx, jw, we)
		}
	}
	return e.durable(ctx, jw, we)
}

func (e *Executor) outcomeResult(ctx context.Context, we model.WorkEpoch) (RunResult, error) {
	o, err := e.st.LoadOutcome(ctx, e.auth, we)
	if err != nil {
		return refusedBy(err, "")
	}
	r := RunResult{Disposition: DispDone, Outcome: o}
	if o.Class == model.OutcomeUnknown {
		r.Disposition = DispNeedsRecover
	}
	return r, nil
}

// durable routes a window with durable state; it never dispatches.
func (e *Executor) durable(ctx context.Context, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	o, err := e.st.LoadOutcome(ctx, e.auth, we)
	if err != nil {
		return refusedBy(err, "")
	}
	switch o.Class {
	case model.OutcomeEmpty, model.OutcomeAllRejected, model.OutcomePartial, model.OutcomeMapped, model.OutcomeStale, model.OutcomeDenied, model.OutcomeUnavailable,
		model.OutcomeFailed, model.OutcomeCancelled, model.OutcomeSchemaInvalid:
		return RunResult{Disposition: DispDone, Outcome: o}, nil
	case model.OutcomeUnknown:
		return RunResult{Disposition: DispNeedsRecover, Outcome: o}, nil
	case model.OutcomeSelected:
		return e.withSession(ctx, jw, we, func(s *session) (RunResult, error) { return e.postSelected(ctx, s, jw, we) })
	}
	last := jw.attempts[len(jw.attempts)-1]
	switch {
	case last.Status == "queued":
		return RunResult{Disposition: DispNeedsRecover, Outcome: o, Reason: model.ReasonBatchPending}, nil
	case last.Status == "intent":
		if last.JobID != jw.job.ID {
			return RunResult{Disposition: DispBusy, Outcome: o}, nil // another job holds the dispatch claim
		}
		s, err := e.begin(ctx, jw.job.ID)
		if err != nil {
			if isBusy(err) {
				return RunResult{Disposition: DispBusy, Outcome: o}, nil
			}
			return refusedBy(err, "")
		}
		s.close()
		return e.outcomeResult(ctx, we) // taking the lease turns a dead intent into unknown
	case last.Status == "ok" && last.Accepted:
		return e.withSession(ctx, jw, we, func(s *session) (RunResult, error) { return e.postAccepted(ctx, s, jw, we, last) })
	}
	return RunResult{Disposition: DispNeedsRecover, Outcome: o, Reason: model.ReasonCode(last.Disposition)}, nil
}

func (e *Executor) withSession(ctx context.Context, jw jobWork, we model.WorkEpoch, f func(*session) (RunResult, error)) (RunResult, error) {
	s, err := e.begin(ctx, jw.job.ID)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		return refusedBy(err, "")
	}
	defer s.close()
	return f(s)
}

// ------------------------------------------------------------------ post-accept processing

func homeOf(input []byte) string {
	var w model.WireConversation
	if json.Unmarshal(input, &w) != nil {
		return ""
	}
	return w.ContextID
}

func holeResult(err error) (RunResult, error) {
	return refusedBy(err, model.ReasonRawUnavailable)
}

// checkSemantic refuses a pinned config whose semantic versions this code does not implement:
// the mapping would otherwise be recorded under a MapperID/ConfigID it was not produced by.
// It reads only the stored config: no live dependency is needed.
func checkSemantic(cfg model.ExtractionConfig) error {
	if cfg.MappingVersion != model.MappingVersion || (cfg.ResolverVersion != model.ResolverVersion && cfg.ResolverVersion != model.ResolverExactVersion) || cfg.TimePolicy != model.TimePolicyVersion ||
		cfg.OutputSchemaVer != extraction.OutputSchemaVersion || cfg.VisibleParts != model.VisiblePartsVersion {
		return model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	return nil
}

func (e *Executor) postAccepted(ctx context.Context, s *session, jw jobWork, we model.WorkEpoch, att model.AttemptRecord) (RunResult, error) {
	if err := checkSemantic(jw.job.Config); err != nil {
		return refusedBy(err, "")
	}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	token, err := e.st.ReclaimAcceptedFenced(ctx, e.auth, s.fence, we)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		if isFenceLoss(err) {
			return refusedBy(err, model.ReasonLeaseLost)
		}
		return holeResult(err)
	}
	payload, err := e.st.ReadArtifact(ctx, e.auth, att.OutputSHA, model.EpochRoot(we))
	if err != nil {
		return holeResult(err)
	}
	if sha(payload) != att.OutputSHA {
		return holeResult(fmt.Errorf("morpheus: stored output does not match its digest: %w", model.ErrConflict))
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	return e.publish(ctx, s, jw.job, we, att.ID, att.OutputSHA, payload, token, cp.Window, homeOf(cp.Input))
}

func (e *Executor) postSelected(ctx context.Context, s *session, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	if err := checkSemantic(jw.job.Config); err != nil {
		return refusedBy(err, "")
	}
	so, err := e.st.LoadSelectedOutput(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	if err != nil {
		return holeResult(err)
	}
	return e.mapAndRecord(ctx, s, jw.job, we, so.OutputSHA256, so.Bytes, cp.Window, homeOf(cp.Input))
}

// publish validates an accepted output and either rejects it atomically (schema_invalid, the
// spend stays) or selects and maps it. Every publication step is preceded by a lease check.
func (e *Executor) publish(ctx context.Context, s *session, job model.JobRecord, we model.WorkEpoch, attemptID, outSHA string, payload []byte, token model.ClaimToken, w model.WindowRef, home string) (RunResult, error) {
	out, derr := extraction.DecodeOutput(payload)
	if derr == nil {
		_, derr = out.Validate(w)
	}
	if derr != nil {
		var oe *extraction.OutputError
		if !errors.As(derr, &oe) {
			return refusedBy(derr, "")
		}
		if err := s.check(ctx); err != nil {
			return refusedBy(err, model.ReasonLeaseLost)
		}
		rec := model.SchemaInvalid{WorkEpoch: we, AttemptID: attemptID, OutputSHA256: outSHA, Reason: oe.Reason, Cause: oe.Cause}
		if err := e.st.RejectAccepted(ctx, e.auth, rec, s.fence); err != nil {
			return refusedBy(err, "")
		}
		return e.outcomeResult(ctx, we)
	}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	ok, err := e.st.SelectOutput(ctx, e.auth, we, attemptID, outSHA, token)
	if err != nil {
		return refusedBy(err, "")
	}
	if !ok {
		return refusal(model.ErrConflict, model.ReasonDiscardedDup)
	}
	return e.mapAndRecord(ctx, s, job, we, outSHA, payload, w, home)
}

func (e *Executor) mapAndRecord(ctx context.Context, s *session, job model.JobRecord, we model.WorkEpoch, outSHA string, payload []byte, w model.WindowRef, home string) (RunResult, error) {
	out, err := extraction.DecodeOutput(payload)
	if err != nil {
		return refusedBy(err, "")
	}
	var mo extraction.MappedOutput
	err = storage.WithSliceReader(ctx, e.st, e.auth, func(read storage.SliceReader) error {
		var mapErr error
		mo, mapErr = extraction.MapOutput(out, extraction.MapParams{SpaceID: job.SpaceID, HomeContext: home, WorkKey: we.WorkKey, Epoch: we.Epoch, Window: w, Resolver: job.Config.ResolverVersion, Read: extraction.SliceReader(read)})
		return mapErr
	})
	if err != nil {
		var se *model.StaleError
		if errors.As(err, &se) {
			return refusedBy(err, se.Reason)
		}
		return holeResult(err)
	}
	body := model.MappingBody{Version: model.MappingBodyVersion, Outcome: mo.State}
	for _, it := range mo.Items {
		v := it.Verdict
		d := model.MappingDisposition{LocalID: v.LocalID, Rejected: v.Rejected}
		if v.Rejected {
			d.Reason, d.Cause = v.Reason, v.Cause
		} else {
			d.Notes = v.Notes
			body.Members = append(body.Members, model.MappingMember{Member: *it.Member, Spans: it.Spans})
		}
		body.Dispositions = append(body.Dispositions, d)
	}
	meta, err := body.Meta()
	if err != nil {
		return refusedBy(fmt.Errorf("morpheus: mapping is inconsistent: %w", model.ErrInvalid), "")
	}
	raw, err := model.EncodeMappingBody(body)
	if err != nil {
		return refusedBy(err, "")
	}
	rec := model.MappingRecord{WorkEpoch: we, OutputSHA256: outSHA, MapperID: job.Config.MapperID(), ConfigID: job.ConfigID, BodySHA256: sha(raw), Outcome: meta.Outcome,
		ItemsTotal: meta.ItemsTotal, ItemsAccepted: meta.ItemsAccepted, ItemsRejected: meta.ItemsRejected, Counts: meta.Counts, EvidenceCauses: meta.EvidenceCauses}
	if err := s.check(ctx); err != nil {
		return refusedBy(err, model.ReasonLeaseLost)
	}
	if err := e.st.RecordMapping(ctx, e.auth, rec, raw, s.fence); err != nil {
		return refusedBy(err, "")
	}
	return e.outcomeResult(ctx, we)
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ------------------------------------------------------------------ fresh path

func attemptID(we model.WorkEpoch) string {
	return sha([]byte("morpheus-dispatch/1|" + we.WorkKey + "|" + strconv.FormatInt(we.Epoch, 10)))
}

func (e *Executor) preflight(job model.JobRecord) (runner.Profile, error) {
	cfg := job.Config
	if err := checkSemantic(cfg); err != nil {
		return runner.Profile{}, err
	}
	prof := e.gen.Profile()
	if model.RunnerProfileDigest(prof) != cfg.RunnerProfileID || model.RunnerProfileDigest(cfg.RunnerProfile) != cfg.RunnerProfileID {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if sha([]byte(e.tmpl.Instructions)) != cfg.PromptSHA256 {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if e.tmpl.Limits.MaxTotalTokens != 0 || e.tmpl.Limits.MaxCost != "" {
		return prof, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	cs, err := runner.CompileSchema(e.tmpl.Schema)
	if err != nil {
		return prof, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	if sha(cs.Canonical()) != cfg.SchemaSHA256 {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if cfg.SegmentationSpec != segment.SpecSHA256() || cfg.WireFormat != model.WireFormatVersion {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	if job.Budget.Mode == model.BudgetMetered && e.ps.PriceTableID() != job.PriceTableID {
		return prof, model.Reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	}
	return prof, nil
}

type dispatchRequest struct {
	capture     model.WindowCapture
	request     runner.Request
	fingerprint string
	reserve     int64
	haveCapture bool
}

// prepareRequest shares the exact capture, request, profile and price checks of
// synchronous execution and asynchronous batch preparation. It reserves no money.
func (e *Executor) prepareRequest(ctx context.Context, jw jobWork, we model.WorkEpoch) (dispatchRequest, error) {
	job := jw.job
	prof, err := e.preflight(job)
	if err != nil {
		return dispatchRequest{}, err
	}
	cp, err := e.st.LoadCapture(ctx, e.auth, we)
	have := err == nil
	switch {
	case have:
		if cp.Window.Key != jw.work.WindowKey || cp.ConfigID != job.ConfigID {
			return dispatchRequest{}, model.Reasoned(model.ErrConflict, model.ReasonCaptureMismatch)
		}
	case errors.Is(err, model.ErrNotFound):
		if len(jw.attempts) != 0 {
			return dispatchRequest{}, err // retry must use the original capture, never recut
		}
		if cp, err = e.buildWindow(ctx, jw, we); err != nil {
			return dispatchRequest{}, err
		}
	default:
		return dispatchRequest{}, model.Reasoned(err, model.ReasonRawUnavailable)
	}
	req := runner.Request{TaskID: we.WorkKey, AttemptID: attemptID(we), Instructions: e.tmpl.Instructions, Input: string(cp.Input),
		Schema: append([]byte(nil), e.tmpl.Schema...), Limits: e.tmpl.Limits}
	if len(jw.attempts) != 0 {
		req.AttemptID = sha([]byte("morpheus-transport-retry/1|" + jw.attempts[0].ID))
	}
	if _, _, err := runner.Prepare(req); err != nil {
		return dispatchRequest{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	fp, err := runner.Fingerprint(req, prof)
	if err != nil {
		return dispatchRequest{}, model.Reasoned(model.ErrInvalid, model.ReasonUnsupportedMode)
	}
	reserve, rerr := e.ps.Reserve(prof, req)
	if rerr != nil || reserve < 0 || (job.Budget.Mode == model.BudgetMetered && reserve <= 0) {
		return dispatchRequest{}, model.Reasoned(model.ErrConflict, model.ReasonBudgetUnknown)
	}
	return dispatchRequest{cp, req, fp, reserve, have}, nil
}

func (e *Executor) fresh(ctx context.Context, jw jobWork, we model.WorkEpoch) (RunResult, error) {
	dp, err := e.prepareRequest(ctx, jw, we)
	if err != nil {
		return refusedBy(err, "")
	}
	job, prof := jw.job, e.gen.Profile()
	cp, req, fp, reserve, have := dp.capture, dp.request, dp.fingerprint, dp.reserve, dp.haveCapture
	s, err := e.begin(ctx, job.ID)
	if err != nil {
		if isBusy(err) {
			return RunResult{Disposition: DispBusy}, nil
		}
		return refusedBy(err, "")
	}
	defer s.close()
	guard := cp.Guard
	if !have {
		ref, err := e.st.CaptureWindow(ctx, e.auth, job.ID, cp)
		if err != nil {
			return refusedBy(err, "")
		}
		guard = ref.Guard
	}
	claim, err := e.st.AdmitAndClaimFenced(ctx, e.auth, s.fence, model.AdmitRequest{WorkEpoch: we, AttemptID: req.AttemptID, Fingerprint: fp, ReservePicoUSD: reserve, Guard: guard})
	if err != nil {
		switch {
		case model.ReasonOf(err) == model.ReasonClaimHeld:
			return RunResult{Disposition: DispBusy}, nil
		case isFenceLoss(err):
			return refusedBy(err, model.ReasonLeaseLost)
		}
		return refusedBy(err, "")
	}
	if claim.Attempt.Status != "intent" {
		jw2, lerr := e.load(ctx, job.ID, we)
		if lerr != nil {
			return refusedBy(lerr, "")
		}
		return e.durable(ctx, jw2, we) // an earlier admission of this attempt: never dispatch twice
	}

	callCtx, cancelCall := context.WithTimeout(ctx, e.cfg.CallTimeout)
	res, rerr2 := e.gen.Run(callCtx, req)
	if res.Status == "" && rerr2 != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		// the per-call deadline hit a dispatched call: an unknown outcome, never a known failure
		res.Status, res.ErrorCode = runner.StatusUnknown, runner.CodeUnknownOutcome
	}
	cancelCall()
	ar, payload := e.attemptResult(prof, req, res, rerr2)
	pend := model.PendingFinalize{WorkEpoch: we, AttemptID: ar.AttemptID, Fence: claim.Token, Processing: s.fence, Result: ar, Payload: payload, PriceTableID: job.PriceTableID}

	cctx, cancel := e.cleanupCtx(ctx)
	defer cancel()
	var out struct {
		accepted bool
		disp     model.ReasonCode
	}
	var aerr error
	if ar.Status == "ok" {
		o, err := e.st.AcceptAttemptResult(cctx, e.auth, ar, payload, claim.Token)
		aerr, out.accepted, out.disp = err, o.Accepted, o.Disposition
	} else {
		aerr = e.st.FinishAttempt(cctx, e.auth, ar, claim.Token)
	}
	if aerr != nil {
		if definiteRefusal(aerr) {
			r, err := refusedBy(aerr, "") // the measured result stays available for a lawful recovery
			r.Pending = &pend
			return r, err
		}
		return RunResult{Disposition: DispNeedsRecover, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	if ar.Status != "ok" {
		return e.outcomeResult(cctx, we)
	}
	if !out.accepted {
		return unacceptedRefusal(out.disp)
	}
	return e.publish(ctx, s, job, we, ar.AttemptID, ar.OutputSHA, payload, claim.Token, cp.Window, homeOf(cp.Input))
}

// definiteRefusal tells a storage answer that refused the write (and would refuse it again)
// from an ambiguous failure (lost reply, transport, cancellation, commit unknown).
func definiteRefusal(err error) bool {
	for _, c := range []error{model.ErrDenied, model.ErrInvalid, model.ErrConflict, model.ErrNotFound, model.ErrStale, model.ErrDeleted} {
		if errors.Is(err, c) {
			return true
		}
	}
	return false
}

// unacceptedRefusal maps an AcceptOutcome with Accepted=false to its refusal.
func unacceptedRefusal(disp model.ReasonCode) (RunResult, error) {
	switch disp {
	case model.ReasonGuardSourceDenied:
		return refusal(model.ErrDenied, disp)
	case model.ReasonSourceTombstoned:
		return refusal(model.ErrDeleted, disp)
	case model.ReasonDiscardedDup:
		return refusal(model.ErrConflict, disp)
	}
	return refusal(model.ErrConflict, model.ReasonLeaseLost) // late_unselected: the claim was taken over
}

// provenNoCall is the Runner's own evidence that nothing reached a provider: a cancelled or
// failed result with a known zero count of provider requests, whether the Backend was entered
// (AdapterAttempts=1, cancelled before sending) or not (AdapterAttempts=0). A cancelled context
// alone, an unknown status or an absent counter is not such evidence.
//
// A typed billing basis is stricter: a counter of zero is read as a no-call only when the basis
// itself says so (valid free_proven/no_request). An uncertain, invalid or contradicting basis
// is never overridden by the counter; the price seam decides and the reserve stays held.
func provenNoCall(status string, u runner.Usage) bool {
	if b := u.Billing; b != nil && (b.Validate() != nil || b.Certainty != runner.BillingFreeProven || b.Evidence != runner.EvidenceNoRequest) {
		return false
	}
	return (status == "cancelled" || status == "failed") && u.ProviderRequests != nil && *u.ProviderRequests == 0
}

func (e *Executor) attemptResult(prof runner.Profile, req runner.Request, res runner.Result, rerr error) (model.AttemptResult, []byte) {
	ar := model.AttemptResult{AttemptID: req.AttemptID, Usage: res.Usage, ErrorCode: string(res.ErrorCode)}
	switch res.Status {
	case runner.StatusOK:
		ar.Status = "ok"
	case runner.StatusFailed:
		ar.Status = "failed"
	case runner.StatusCancelled:
		ar.Status = "cancelled"
	default:
		ar.Status = "unknown"
	}
	if rerr != nil && res.Status == "" {
		ar.Status, ar.ErrorCode = "failed", string(runner.CodeInvalidRequest)
	}
	var payload []byte
	if ar.Status == "ok" {
		payload = []byte(res.Payload)
		if len(payload) == 0 {
			ar.Status, ar.ErrorCode = "failed", string(runner.CodeMalformedResponse)
			payload = nil
		} else {
			ar.OutputSHA = sha(payload)
			ar.ErrorCode = ""
		}
	}
	switch {
	case provenNoCall(ar.Status, res.Usage):
		zero := int64(0)
		ar.Cost = &zero // a proven no-call is a known zero spend, not an unknown one
	default:
		if c, ok := e.ps.Cost(prof, res.Usage); ok {
			ar.Cost = &c
		}
	}
	return ar, payload
}

// buildWindow reads the source, cuts it with segment.Build and returns the capture request of
// the window named by the work (an exact WindowKey match; no match is a stale refusal).
func (e *Executor) buildWindow(ctx context.Context, jw jobWork, we model.WorkEpoch) (model.WindowCapture, error) {
	cfg := jw.job.Config
	obs, err := e.st.ReadObservation(ctx, e.auth, jw.job.SpaceID, jw.work.ConversationID)
	if err != nil {
		return model.WindowCapture{}, err
	}
	if obs.Status != model.ReadOK {
		if obs.Status == model.ReadDenied {
			return model.WindowCapture{}, fmt.Errorf("morpheus: source read denied: %w", model.ErrDenied)
		}
		return model.WindowCapture{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	m := obs.Manifest
	if m.TimeBindingSHA256 != cfg.TimeBindingSHA256 {
		return model.WindowCapture{}, model.Reasoned(model.ErrConflict, model.ReasonConfigMismatch)
	}
	cut, err := e.cutOnce(ctx, cfg, m)
	if err != nil {
		return model.WindowCapture{}, err
	}
	wins, wires := cut.wins, cut.wires
	idx := -1
	for i, w := range wins {
		if w.Key == jw.work.WindowKey {
			idx = i
		}
	}
	if idx < 0 {
		return model.WindowCapture{}, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	setDigest := model.ComputeWindowSetDigest(m.SourceDigest, cfg.SegmentationSpec, cfg.SegmentBytes, cfg.WireFormat, wins)
	return model.WindowCapture{WorkEpoch: we, ConfigID: jw.job.ConfigID, Window: wins[idx], WindowSet: wins, Input: wires[idx],
		Guard: model.JobGuard{SpaceID: m.SpaceID, Principal: e.auth.Principal, ConversationID: jw.work.ConversationID, WorkKey: we.WorkKey, Epoch: we.Epoch,
			SourceDigest: m.SourceDigest, WindowSetDigest: setDigest, WindowKey: wins[idx].Key, ProbeSHA256: m.ProbeSHA256, ActiveLeaf: m.ActiveLeafEventID,
			Sources: guardSources(wins[idx])}}, nil
}

// recuts counts segment cuts of a whole conversation (test hook).
var recuts atomic.Int64

const cutKind = "morpheus-cut"

type cutKey struct{ space, conversation string }

// cutIdentity is what a cut depends on. The manifest fields come from a fresh store
// observation of this very call, so a source change in between can never match.
type cutIdentity struct {
	sourceDigest, probe, leaf, binding, spec, wire string
	segmentBytes                                   int
}

type windowCut struct {
	id    cutIdentity
	wins  []model.WindowRef
	wires [][]byte
}

// cutOnce cuts the observed manifest into its window set. Inside a storage.SourceReuse scope
// the cut is shared by every window of the conversation while the freshly observed manifest
// is identical (digest, probe, leaf, binding) to the one it was cut from.
func (e *Executor) cutOnce(ctx context.Context, cfg model.ExtractionConfig, m model.SourceManifest) (*windowCut, error) {
	id := cutIdentity{m.SourceDigest, m.ProbeSHA256, m.ActiveLeafEventID, m.TimeBindingSHA256, cfg.SegmentationSpec, cfg.WireFormat, cfg.SegmentBytes}
	scope := storage.SourceReuseFrom(ctx)
	key := cutKey{m.SpaceID, m.ConversationID}
	if scope != nil {
		if v, ok := scope.Get(cutKind, key); ok && v.(*windowCut).id == id {
			return v.(*windowCut), nil
		}
	}
	events := map[string]model.ManifestEvent{}
	for _, ev := range m.Path {
		events[ev.EventID] = ev
	}
	recuts.Add(1)
	var parts []segment.Part
	err := storage.WithSliceReader(ctx, e.st, e.auth, func(read storage.SliceReader) error {
		for _, p := range m.Parts {
			ev := events[p.EventID]
			text, err := read(model.WindowSlice{EventID: p.EventID, Role: ev.Role, EventRevision: p.Revision, PartIndex: p.PartIndex, End: p.TextBytes, PartSHA256: p.TextSHA256})
			if err != nil {
				return err
			}
			parts = append(parts, segment.Part{EventID: p.EventID, Revision: p.Revision, PartIndex: p.PartIndex, Role: ev.Role, Speaker: ev.Speaker, Time: model.WireEventTime(ev.OccurredAt, ev.SourceTime), Text: text})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res, err := segment.Build(m.ContextID, parts, cfg.SegmentBytes)
	if err != nil {
		return nil, &model.StaleError{Reason: model.ReasonGuardSourceChanged}
	}
	out := &windowCut{id: id}
	for i, sg := range res.Segments {
		w := model.WindowRef{Ordinal: i + 1, WireSHA256: sha(sg.Wire), WireBytes: len(sg.Wire)}
		for _, ev := range sg.Events {
			mp := m.Parts[ev.PartPos]
			me := events[mp.EventID]
			w.Slices = append(w.Slices, model.WindowSlice{Alias: ev.Alias, EventID: mp.EventID, Role: me.Role, EventRevision: mp.Revision, PartIndex: mp.PartIndex,
				Start: ev.Start, End: ev.End, Sliced: ev.Sliced, PartSHA256: mp.TextSHA256, OccurredAt: me.OccurredAt, SourceTime: me.SourceTime, Zone: me.Zone})
		}
		w.Key = model.ComputeWindowKey(model.WindowKeyInput{SegmentationSpec: cfg.SegmentationSpec, SegmentBytes: cfg.SegmentBytes, WireFormat: cfg.WireFormat,
			ConversationID: m.ConversationID, ContextID: m.ContextID, WireSHA256: w.WireSHA256, Slices: w.KeySlices()})
		out.wins = append(out.wins, w)
		out.wires = append(out.wires, sg.Wire)
	}
	if scope != nil {
		scope.Put(cutKind, key, out)
	}
	return out, nil
}

// guardSources derives the guard sources of a window: one entry per event in order, the part
// hashes indexed by part index ("" for parts of the event outside the window).
func guardSources(w model.WindowRef) []model.GuardSource {
	var out []model.GuardSource
	for _, sl := range w.Slices {
		if n := len(out); n == 0 || out[n-1].EventID != sl.EventID {
			out = append(out, model.GuardSource{EventID: sl.EventID, Revision: sl.EventRevision})
		}
		g := &out[len(out)-1]
		for len(g.PartSHA256) <= sl.PartIndex {
			g.PartSHA256 = append(g.PartSHA256, "")
		}
		g.PartSHA256[sl.PartIndex] = sl.PartSHA256
	}
	return out
}

// ------------------------------------------------------------------ finalize

// verifyPending binds a pending result to the persisted attempt: the attempt ID repeats
// consistently, the attempt exists in the named (possibly old) epoch of the named work, it was
// admitted by the job named in Processing, and the price table is the one pinned by THAT job.
// An old epoch or a lost lease do not matter: late accounting stays allowed.
func (e *Executor) verifyPending(ctx context.Context, p model.PendingFinalize) (model.AttemptRecord, error) {
	mismatch := func() (model.AttemptRecord, error) {
		return model.AttemptRecord{}, fmt.Errorf("morpheus: pending result does not match its persisted attempt: %w", model.ErrConflict)
	}
	if err := p.WorkEpoch.Validate(); err != nil {
		return model.AttemptRecord{}, err
	}
	if p.AttemptID == "" || p.Result.AttemptID != p.AttemptID {
		return mismatch()
	}
	wd, err := e.st.LoadWork(ctx, e.auth, p.WorkEpoch.WorkKey)
	if err != nil {
		return model.AttemptRecord{}, err
	}
	var att model.AttemptRecord
	found := false
	for _, ep := range wd.Epochs {
		if ep.Epoch != p.WorkEpoch.Epoch {
			continue
		}
		for _, a := range ep.Attempts {
			if a.ID == p.AttemptID {
				att, found = a, true
			}
		}
	}
	if !found || att.WorkEpoch != p.WorkEpoch || att.JobID == "" || att.JobID != p.Processing.JobID {
		return mismatch()
	}
	job, err := e.st.LoadJob(ctx, e.auth, att.JobID)
	if err != nil {
		return model.AttemptRecord{}, err
	}
	if p.PriceTableID != job.PriceTableID {
		return model.AttemptRecord{}, model.Reasoned(model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	}
	return att, nil
}

// Finalize repeats the identical acceptance of an unconfirmed result, bounded, on a context
// that survives cancellation. It never dispatches and never reprices. A definite storage
// refusal is returned as such; only an ambiguous failure stays pending. A confirmed write
// returns the verified identity and the durable outcome: it is accounting, not completion of
// the window (an unknown outcome stays needs_recover, a selected output still needs Resume).
func (e *Executor) Finalize(ctx context.Context, p model.PendingFinalize) (RunResult, error) {
	cctx, cancel := e.cleanupCtx(ctx)
	defer cancel()
	var att model.AttemptRecord
	var err error
	for i := 0; i < e.cfg.Cleanup.MaxAttempts; i++ {
		if i > 0 {
			select {
			case <-cctx.Done():
			case <-time.After(e.cfg.Cleanup.Backoff):
			}
		}
		if att, err = e.verifyPending(cctx, p); err == nil || definiteRefusal(err) || cctx.Err() != nil {
			break
		}
	}
	if err != nil {
		if definiteRefusal(err) {
			return refusedBy(err, "")
		}
		// identity could not be verified (transient read failure or deadline): nothing was
		// written, the exact pending stays available
		pend := p
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: p.WorkEpoch}, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	we := att.WorkEpoch
	last := errors.New("morpheus: finalize not attempted")
	var out storage.AcceptOutcome
	for i := 0; i < e.cfg.Cleanup.MaxAttempts && cctx.Err() == nil; i++ {
		if i > 0 {
			select {
			case <-cctx.Done():
			case <-time.After(e.cfg.Cleanup.Backoff):
			}
			if cctx.Err() != nil {
				break
			}
		}
		if p.Result.Status == "ok" {
			out, last = e.st.AcceptAttemptResult(cctx, e.auth, p.Result, p.Payload, p.Fence)
		} else {
			last = e.st.FinishAttempt(cctx, e.auth, p.Result, p.Fence)
		}
		if last == nil {
			break
		}
		if definiteRefusal(last) {
			r, err := refusedBy(last, "")
			r.Outcome.WorkEpoch = we
			pend := p
			r.Pending = &pend
			return r, err
		}
	}
	if last != nil {
		pend := p
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: we}, Pending: &pend, Reason: model.ReasonFinalizeUnconfirmed}, nil
	}
	if p.Result.Status == "ok" && !out.Accepted {
		r, err := unacceptedRefusal(out.Disposition)
		r.Outcome.WorkEpoch = we
		return r, err
	}
	o, lerr := e.st.LoadOutcome(cctx, e.auth, we)
	if lerr != nil {
		// the accounting write is confirmed; only the read-back failed
		return RunResult{Disposition: DispNeedsRecover, Outcome: model.WindowOutcome{WorkEpoch: we}}, nil
	}
	return RunResult{Disposition: dispositionOf(o), Outcome: o}, nil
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
