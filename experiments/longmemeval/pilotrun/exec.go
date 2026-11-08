package pilotrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/runner"
)

// Gate bounds active metered calls of one model across all stages and lanes (shared slots).
type Gate interface {
	Acquire(ctx context.Context) (release func(), err error)
}

// Slots is a counting Gate.
type Slots chan struct{}

// NewSlots returns n shared slots.
func NewSlots(n int) Slots { return make(Slots, n) }

// Acquire waits for a free slot or the context.
func (s Slots) Acquire(ctx context.Context) (func(), error) {
	select {
	case s <- struct{}{}:
		return func() { <-s }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Stop reasons recorded by the executor.
const (
	StopReasonCallCap = "call_cap"
	StopReasonBudget  = "budget_stop"
)

type jrec struct {
	Type        string          `json:"type"` // started | finished | stop
	Task        string          `json:"task"`
	Attempt     int             `json:"attempt,omitempty"` // 1-based
	AttemptID   string          `json:"attempt_id,omitempty"`
	Identity    string          `json:"identity,omitempty"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	Status      string          `json:"status,omitempty"`
	ErrorCode   string          `json:"error_code,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Accepted    bool            `json:"accepted,omitempty"`
	ElapsedMS   int64           `json:"elapsed_ms,omitempty"`
	InTokens    *int64          `json:"input_tokens,omitempty"`
	OutTokens   *int64          `json:"output_tokens,omitempty"`
	CostPico    *int64          `json:"cost_pico_usd,omitempty"` // known metered cost of the attempt
	Reason      string          `json:"reason,omitempty"`
	At          string          `json:"at,omitempty"`
}

// AttemptView is one attempt as read back from the journal.
type AttemptView struct {
	N         int
	Ref       string // durable journal reference
	Finished  bool
	Status    runner.Status
	ErrorCode string
	Payload   json.RawMessage // verbatim normalized payload (ok only)
	Accepted  bool
	ElapsedMS int64
	In, Out   *int64
	CostPico  *int64
}

// TaskView is the replayed state of one task.
type TaskView struct {
	ID       string
	Identity string
	Attempts []AttemptView
	Accepted bool
	Stop     string // reason of the latest stop record not superseded by a later attempt
}

// Journal is a durable JSONL call journal of one stage directory, locked against two processes.
type Journal struct {
	mu    sync.Mutex
	f     *os.File
	lock  *os.File
	tasks map[string]*TaskView
	order []string
	Torn  bool
}

const journalName = "calls.jsonl"

// OpenJournal creates dir, takes an exclusive process lock, replays the journal (a torn last
// line is dropped) and turns every dangling started attempt into an explicit unknown outcome.
func OpenJournal(dir string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	lk, err := os.OpenFile(filepath.Join(dir, "LOCK"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lk.Close()
		return nil, fmt.Errorf("pilotrun: journal %s is busy", dir)
	}
	j := &Journal{lock: lk, tasks: map[string]*TaskView{}}
	path := filepath.Join(dir, journalName)
	if b, err := os.ReadFile(path); err == nil {
		good := 0
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var r jrec
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				j.Torn = true
				break
			}
			good += len(sc.Bytes()) + 1
			j.apply(r)
		}
		if good < len(b) {
			j.Torn = true
			if err := os.Truncate(path, int64(good)); err != nil {
				return nil, err
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if j.f, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return nil, err
	}
	for _, id := range append([]string(nil), j.order...) {
		for _, a := range j.tasks[id].Attempts {
			if !a.Finished {
				if err := j.append(jrec{Type: "finished", Task: id, Attempt: a.N, AttemptID: a.Ref, Status: string(runner.StatusUnknown),
					ErrorCode: string(runner.CodeUnknownOutcome)}); err != nil {
					return nil, err
				}
			}
		}
	}
	return j, nil
}

// Close releases the lock.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	err := j.f.Close()
	j.lock.Close()
	return err
}

func (j *Journal) apply(r jrec) {
	t := j.tasks[r.Task]
	if t == nil {
		t = &TaskView{ID: r.Task}
		j.tasks[r.Task] = t
		j.order = append(j.order, r.Task)
	}
	switch r.Type {
	case "started":
		t.Identity = r.Identity
		t.Stop = ""
		t.Attempts = append(t.Attempts, AttemptView{N: r.Attempt, Ref: r.AttemptID})
	case "finished":
		for i := range t.Attempts {
			if t.Attempts[i].N == r.Attempt {
				a := &t.Attempts[i]
				a.Finished, a.Status, a.ErrorCode, a.Payload, a.Accepted = true, runner.Status(r.Status), r.ErrorCode, r.Payload, r.Accepted
				a.ElapsedMS, a.In, a.Out, a.CostPico = r.ElapsedMS, r.InTokens, r.OutTokens, r.CostPico
				if r.Accepted {
					t.Accepted = true
				}
			}
		}
	case "stop":
		t.Stop = r.Reason
	}
}

func (j *Journal) append(r jrec) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r.At = time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := j.f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := j.f.Sync(); err != nil {
		return err
	}
	j.apply(r)
	return nil
}

// Task returns a copy of the replayed state (nil if the task never appeared).
func (j *Journal) Task(id string) *TaskView {
	j.mu.Lock()
	defer j.mu.Unlock()
	t := j.tasks[id]
	if t == nil {
		return nil
	}
	c := *t
	c.Attempts = append([]AttemptView(nil), t.Attempts...)
	return &c
}

// CallTask is one unit of work: a request and the acceptance rule of its result.
type CallTask struct {
	ID       string         // stable, unique in the stage
	Identity string         // request identity; a journal with another identity refuses the task
	Req      runner.Request // TaskID is set by the executor; AttemptID is derived per attempt
	// Accept inspects an ok result. Not accepted ok results count as a used attempt (a protocol
	// miss); they are retried within MaxAttempts.
	Accept      func(res runner.Result) bool
	MaxAttempts int
	// RetryNonOK retries failed/cancelled/unknown attempts within MaxAttempts after a short
	// backoff. When false, a non-ok attempt ends the task (the judge: its record model has no
	// retry after a missing response).
	RetryNonOK bool
}

// Exec runs CallTasks of one stage with a durable journal, the shared ledger and a shared gate.
type Exec struct {
	Stage    string
	RunID    string
	Dir      string
	Backend  runner.Backend
	Ledger   *artifact.Ledger
	Gate     Gate // optional shared per-model slots
	Workers  int
	Timeout  time.Duration
	Backoff  []time.Duration
	Provider string
	Model    string

	// Metered billing. Ignored when the backend kind ends in "-cli" (subscription).
	Price    *artifact.PriceTable
	PriceSHA string
	PriceKey string
	Ceiling  artifact.Money
	StageCap artifact.Money // 0: none

	// Subscription: cap on recorded calls of the stage (0: none).
	MaxCalls int
}

// RunReport counts what one invocation did.
type RunReport struct {
	Dispatched   int
	AlreadyDone  int
	Exhausted    int
	Stopped      bool
	StopReason   string
	Unexecuted   []string // task ids that were not completed because of the stop (full remainder)
	NotDispatchd int
}

func (e *Exec) sub() bool {
	k := e.Backend.Profile().Kind
	return len(k) > 4 && k[len(k)-4:] == "-cli"
}

func attemptID(task string, n int) (string, error) {
	return artifact.HashArray("lme-attempt/1", task, n)
}

func (e *Exec) backoff(k int) time.Duration {
	if len(e.Backoff) == 0 {
		return 0
	}
	return e.Backoff[min(k, len(e.Backoff)-1)]
}

// Run executes the tasks not yet accepted. On a budget or call-cap stop it dispatches nothing
// new, lets in-flight calls settle and records a stop for EVERY unfinished task, so the
// remainder stays explicit and the schedule is never replaced.
func (e *Exec) Run(ctx context.Context, j *Journal, tasks []CallTask) (RunReport, error) {
	var rep RunReport
	if e.Workers < 1 {
		e.Workers = 1
	}
	if e.Timeout == 0 {
		e.Timeout = 300 * time.Second
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.ID == "" || t.Identity == "" || t.Accept == nil || t.MaxAttempts < 1 || seen[t.ID] {
			return rep, fmt.Errorf("pilotrun: bad or duplicate task %q", t.ID)
		}
		seen[t.ID] = true
		if v := j.Task(t.ID); v != nil && v.Identity != "" && v.Identity != t.Identity {
			return rep, fmt.Errorf("pilotrun: task %s differs from the journal identity", t.ID)
		}
	}
	var (
		mu       sync.Mutex
		stopOnce sync.Once
		stopped  string
		fatal    error
		wg       sync.WaitGroup
		ch       = make(chan CallTask)
	)
	setStop := func(reason string) { stopOnce.Do(func() { mu.Lock(); stopped = reason; mu.Unlock() }) }
	isStopped := func() bool { mu.Lock(); defer mu.Unlock(); return stopped != "" || fatal != nil }
	for w := 0; w < e.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range ch {
				if isStopped() {
					continue
				}
				reason, err := e.runTask(ctx, j, t, &rep, &mu)
				if err != nil {
					mu.Lock()
					if fatal == nil {
						fatal = err
					}
					mu.Unlock()
				}
				if reason != "" {
					setStop(reason)
				}
			}
		}()
	}
feed:
	for _, t := range tasks {
		if v := j.Task(t.ID); v != nil && v.Accepted {
			mu.Lock()
			rep.AlreadyDone++
			mu.Unlock()
			continue
		}
		select {
		case ch <- t:
		case <-ctx.Done():
			break feed
		}
		if isStopped() {
			break
		}
	}
	close(ch)
	wg.Wait()
	rep.Stopped, rep.StopReason = stopped != "", stopped
	if fatal != nil {
		return rep, fatal
	}
	if stopped != "" {
		for _, t := range tasks {
			v := j.Task(t.ID)
			if v != nil && (v.Accepted || len(v.Attempts) >= t.MaxAttempts) {
				continue
			}
			if err := j.append(jrec{Type: "stop", Task: t.ID, Reason: stopped}); err != nil {
				return rep, err
			}
			rep.Unexecuted = append(rep.Unexecuted, t.ID)
		}
		sort.Strings(rep.Unexecuted)
	}
	return rep, ctx.Err()
}

func (e *Exec) runTask(ctx context.Context, j *Journal, t CallTask, rep *RunReport, mu *sync.Mutex) (stopReason string, err error) {
	v := j.Task(t.ID)
	used := 0
	if v != nil {
		if v.Accepted {
			return "", nil
		}
		used = len(v.Attempts)
		if used > 0 && !t.RetryNonOK {
			// A previous non-ok attempt ended a no-retry task; an unaccepted ok result continues.
			if last := v.Attempts[used-1]; last.Status != runner.StatusOK {
				return "", nil
			}
		}
	}
	waits := 0
	for ; used < t.MaxAttempts; used++ {
		if ctx.Err() != nil {
			return "", nil
		}
		called, acc, ok, reason, err := e.attempt(ctx, j, t, used+1)
		if err != nil || reason != "" {
			return reason, err
		}
		if !called {
			return "", nil // cancelled while waiting for a slot
		}
		mu.Lock()
		rep.Dispatched++
		mu.Unlock()
		if acc {
			return "", nil
		}
		if !ok && !t.RetryNonOK {
			return "", nil
		}
		if !ok && used+1 < t.MaxAttempts {
			select {
			case <-time.After(e.backoff(waits)):
			case <-ctx.Done():
				return "", nil
			}
			waits++
		}
	}
	mu.Lock()
	rep.Exhausted++
	mu.Unlock()
	return "", nil
}

// attempt performs one call. It returns accepted, statusOK, a stop reason (no call was made) or
// a fatal error.
func (e *Exec) attempt(ctx context.Context, j *Journal, t CallTask, n int) (called, accepted, statusOK bool, stop string, err error) {
	aid, err := attemptID(t.ID, n)
	if err != nil {
		return false, false, false, "", err
	}
	req := t.Req
	req.TaskID, req.AttemptID = t.ID, aid
	fp, err := runner.Fingerprint(req, e.Backend.Profile())
	if err != nil {
		return false, false, false, "", fmt.Errorf("pilotrun: request invalid before dispatch: %w", err)
	}
	if e.Gate != nil {
		release, gerr := e.Gate.Acquire(ctx)
		if gerr != nil {
			return false, false, false, "", nil
		}
		defer release()
	}
	rid, err := artifact.ReservationID(e.RunID, aid)
	if err != nil {
		return false, false, false, "", err
	}
	res := artifact.Reservation{ReservationID: rid, Stage: e.Stage, Provider: e.Provider, Model: e.Model, RunID: e.RunID, AttemptID: aid}
	if e.sub() {
		if err := e.Ledger.StartSubscriptionCall(res, e.MaxCalls); err != nil {
			if errors.Is(err, artifact.ErrCallCap) {
				return false, false, false, StopReasonCallCap, nil
			}
			return false, false, false, "", err
		}
	} else {
		in := int64(len(req.Instructions) + len(req.Input) + len(req.Schema) + 1024)
		if res.Amount, err = e.Price.WorstCase(e.PriceKey, in, int64(req.Limits.MaxOutputTokens)); err != nil {
			return false, false, false, "", err
		}
		if e.StageCap > 0 {
			err = e.Ledger.ReserveStage(res, e.Ceiling, e.StageCap)
		} else {
			err = e.Ledger.Reserve(res, e.Ceiling)
		}
		if err != nil {
			if errors.Is(err, artifact.ErrCeiling) {
				return false, false, false, StopReasonBudget, nil
			}
			return false, false, false, "", err
		}
	}
	if err := j.append(jrec{Type: "started", Task: t.ID, Attempt: n, AttemptID: aid, Identity: t.Identity, Fingerprint: fp}); err != nil {
		return false, false, false, "", err
	}
	cctx, cancel := context.WithTimeout(ctx, e.Timeout)
	start := time.Now()
	result, runErr := runner.Run(cctx, e.Backend, req)
	cancel()
	elapsed := time.Since(start).Milliseconds()

	fin := jrec{Type: "finished", Task: t.ID, Attempt: n, AttemptID: aid, Status: string(result.Status), ErrorCode: string(result.ErrorCode),
		ElapsedMS: elapsed, InTokens: result.Usage.InputTokens, OutTokens: result.Usage.OutputTokens}
	if runErr != nil && fin.ErrorCode == "" {
		fin.Status, fin.ErrorCode = string(runner.StatusFailed), string(runner.CodeInvalidRequest)
	}
	if result.Status == runner.StatusOK && runErr == nil {
		fin.Payload = append(json.RawMessage(nil), result.Payload...)
		fin.Accepted = t.Accept(result)
	}
	cost, settleErr := e.settle(rid, result)
	if cost != nil {
		fin.CostPico = cost
	}
	if err := j.append(fin); err != nil {
		return false, false, false, "", err
	}
	if settleErr != nil {
		return true, fin.Accepted, fin.Status == string(runner.StatusOK), "", fmt.Errorf("pilotrun: ledger update failed after attempt %s was recorded: %w", aid, settleErr)
	}
	return true, fin.Accepted, fin.Status == string(runner.StatusOK), "", nil
}

// settle closes the ledger entry: subscription usage is recorded; metered unknown cost keeps
// its reservation; a confirmed zero provider requests releases it.
func (e *Exec) settle(rid string, r runner.Result) (*int64, error) {
	u := r.Usage
	if e.sub() {
		return nil, e.Ledger.FinishSubscriptionCall(rid, artifact.SubscriptionUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens})
	}
	if u.ProviderRequests != nil && *u.ProviderRequests == 0 {
		z := int64(0)
		return &z, e.Ledger.Release(rid)
	}
	c := artifact.DeriveCost(e.Price, e.PriceSHA, e.PriceKey, u)
	if m, ok := c.Known(); ok {
		v := int64(m)
		return &v, e.Ledger.Settle(rid, m)
	}
	return nil, nil
}

// ReadTasks replays a stage journal read-only (no lock, no repair; a torn tail is ignored).
// Dangling attempts stay unfinished. A missing journal is an empty result.
func ReadTasks(dir string) (map[string]*TaskView, error) {
	j := &Journal{tasks: map[string]*TaskView{}}
	b, err := os.ReadFile(filepath.Join(dir, journalName))
	if os.IsNotExist(err) {
		return j.tasks, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var r jrec
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			break
		}
		j.apply(r)
	}
	return j.tasks, nil
}

// writeReplace atomically replaces a small state file (temp file, fsync, rename, directory sync).
func writeReplace(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return artifact.SyncDir(filepath.Dir(path))
}
