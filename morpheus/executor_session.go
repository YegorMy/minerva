package morpheus

import (
	"context"
	"sync/atomic"
	"time"

	"aluna/minerva/model"
)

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
