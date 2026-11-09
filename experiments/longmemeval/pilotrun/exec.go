package pilotrun

import (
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
	Reasoning   *int64          `json:"reasoning_tokens,omitempty"`
	CostPico    *int64          `json:"cost_pico_usd,omitempty"` // known metered cost of the attempt
	Reason      string          `json:"reason,omitempty"`
	At          string          `json:"at,omitempty"`
}

// AttemptView is one attempt as read back from the journal.
type AttemptView struct {
	N         int
	Ref       string // durable journal reference
	Finished  bool
	Intent    bool // durable intent only: no started record yet, so the ledger decides whether a call was possible
	Status    runner.Status
	ErrorCode string
	Payload   json.RawMessage // verbatim normalized payload (ok only)
	Accepted  bool
	ElapsedMS int64
	In, Out   *int64
	Reasoning *int64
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
	needNL := false
	if b, err := os.ReadFile(path); err == nil {
		good, torn, noNL, rerr := j.replay(b)
		if rerr != nil {
			lk.Close()
			return nil, fmt.Errorf("pilotrun: journal %s is corrupt (left untouched): %w", path, rerr)
		}
		if torn {
			j.Torn = true
			if err := os.Truncate(path, int64(good)); err != nil {
				lk.Close()
				return nil, err
			}
		}
		needNL = noNL
	} else if !os.IsNotExist(err) {
		lk.Close()
		return nil, err
	}
	if j.f, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return nil, err
	}
	if needNL { // a complete final record without its newline: terminate it before any append
		if _, err := j.f.Write([]byte{'\n'}); err != nil {
			return nil, err
		}
		if err := j.f.Sync(); err != nil {
			return nil, err
		}
	}
	for _, id := range append([]string(nil), j.order...) {
		for _, a := range j.tasks[id].Attempts {
			if !a.Finished && !a.Intent { // a bare intent is reconciled against the ledger by Exec.Run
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

// replay parses a whole journal strictly. Only an incomplete FINAL line (no newline, not valid
// JSON) is a repairable torn tail; a malformed or inconsistent complete line anywhere is
// corruption and fails closed. A valid final record without a newline is kept (noNL).
func (j *Journal) replay(b []byte) (good int, torn, noNL bool, err error) {
	pos, line := 0, 0
	for pos < len(b) {
		line++
		i := bytes.IndexByte(b[pos:], '\n')
		if i < 0 {
			var r jrec
			if json.Unmarshal(b[pos:], &r) != nil {
				return pos, true, false, nil
			}
			if err := j.applyStrict(r); err != nil {
				return 0, false, false, fmt.Errorf("line %d: %w", line, err)
			}
			return len(b), false, true, nil
		}
		var r jrec
		if err := json.Unmarshal(b[pos:pos+i], &r); err != nil {
			return 0, false, false, fmt.Errorf("line %d: malformed record: %v", line, err)
		}
		if err := j.applyStrict(r); err != nil {
			return 0, false, false, fmt.Errorf("line %d: %w", line, err)
		}
		pos += i + 1
	}
	return pos, false, false, nil
}

// applyStrict validates the event transition and applies the record.
func (j *Journal) applyStrict(r jrec) error {
	if err := j.check(r); err != nil {
		return err
	}
	j.apply(r)
	return nil
}

func (j *Journal) check(r jrec) error {
	if r.Task == "" {
		return errors.New("record without task")
	}
	t := j.tasks[r.Task]
	switch r.Type {
	case "intent", "started":
		if r.Attempt < 1 {
			return fmt.Errorf("%s of task %s without attempt number", r.Type, r.Task)
		}
		if t != nil && len(t.Attempts) >= r.Attempt && r.Type == "started" {
			a := t.Attempts[r.Attempt-1]
			if a.Finished || (r.AttemptID != "" && a.Ref != "" && a.Ref != r.AttemptID) {
				return fmt.Errorf("started of task %s attempt %d does not match its intent", r.Task, r.Attempt)
			}
			return nil
		}
		n := 0
		if t != nil {
			n = len(t.Attempts)
			if n > 0 && !t.Attempts[n-1].Finished {
				return fmt.Errorf("task %s attempt %d begins while attempt %d is unfinished", r.Task, r.Attempt, n)
			}
		}
		if r.Attempt != n+1 {
			return fmt.Errorf("task %s attempt %d out of sequence (have %d)", r.Task, r.Attempt, n)
		}
	case "finished":
		if t == nil || r.Attempt < 1 || r.Attempt > len(t.Attempts) {
			return fmt.Errorf("finished of unknown attempt %s/%d", r.Task, r.Attempt)
		}
		a := t.Attempts[r.Attempt-1]
		if a.Finished || (r.AttemptID != "" && a.Ref != r.AttemptID) {
			return fmt.Errorf("finished of task %s attempt %d is duplicate or not bound to its attempt", r.Task, r.Attempt)
		}
	case "void":
		if t == nil || len(t.Attempts) == 0 || len(t.Attempts) != r.Attempt || t.Attempts[r.Attempt-1].Finished {
			return fmt.Errorf("void of task %s attempt %d is not the open last attempt", r.Task, r.Attempt)
		}
	case "stop":
	default:
		return fmt.Errorf("unknown record type %q", r.Type)
	}
	return nil
}

func (j *Journal) apply(r jrec) {
	t := j.tasks[r.Task]
	if t == nil {
		t = &TaskView{ID: r.Task}
		j.tasks[r.Task] = t
		j.order = append(j.order, r.Task)
	}
	switch r.Type {
	case "intent":
		t.Identity = r.Identity
		t.Stop = ""
		t.Attempts = append(t.Attempts, AttemptView{N: r.Attempt, Ref: r.AttemptID, Intent: true})
	case "started":
		t.Identity = r.Identity
		t.Stop = ""
		if len(t.Attempts) < r.Attempt {
			t.Attempts = append(t.Attempts, AttemptView{N: r.Attempt, Ref: r.AttemptID})
		} else {
			t.Attempts[r.Attempt-1].Intent = false
		}
	case "void":
		t.Attempts = t.Attempts[:len(t.Attempts)-1]
	case "finished":
		a := &t.Attempts[r.Attempt-1]
		a.Finished, a.Status, a.ErrorCode, a.Payload, a.Accepted = true, runner.Status(r.Status), r.ErrorCode, r.Payload, r.Accepted
		a.ElapsedMS, a.In, a.Out, a.CostPico = r.ElapsedMS, r.InTokens, r.OutTokens, r.CostPico
		a.Reasoning = r.Reasoning
		if r.Accepted {
			t.Accepted = true
		}
	case "stop":
		t.Stop = r.Reason
		if t.Identity == "" {
			t.Identity = r.Identity // a stop before any attempt still pins the request it stopped
		}
	}
}

func (j *Journal) append(r jrec) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.check(r); err != nil {
		return err
	}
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
	return visible(t)
}

// visible copies a task view without a trailing bare-intent attempt: until it is reconciled with
// the ledger it is neither a call nor a consumed attempt.
func visible(t *TaskView) *TaskView {
	c := *t
	c.Attempts = append([]AttemptView(nil), t.Attempts...)
	if n := len(c.Attempts); n > 0 && c.Attempts[n-1].Intent && !c.Attempts[n-1].Finished {
		c.Attempts = c.Attempts[:n-1]
	}
	return &c
}

// reconcile settles every bare intent left by a crash against the authoritative ledger. Without
// a used reservation id the provider could not have been dispatched: the intent is voided (no
// call, no attempt consumed). With a used id the reservation stays counted and the attempt
// becomes an explicit unknown outcome.
func (e *Exec) reconcile(j *Journal) error {
	j.mu.Lock()
	var pend []AttemptView
	var ids []string
	for _, id := range j.order {
		if as := j.tasks[id].Attempts; len(as) > 0 && as[len(as)-1].Intent && !as[len(as)-1].Finished {
			pend, ids = append(pend, as[len(as)-1]), append(ids, id)
		}
	}
	j.mu.Unlock()
	if len(pend) == 0 {
		return nil
	}
	tot, err := e.Ledger.Totals()
	if err != nil {
		return err
	}
	for i, a := range pend {
		rid, err := artifact.ReservationID(e.RunID, a.Ref)
		if err != nil {
			return err
		}
		rec := jrec{Type: "void", Task: ids[i], Attempt: a.N, AttemptID: a.Ref}
		if tot.UsedID(rid) {
			rec = jrec{Type: "finished", Task: ids[i], Attempt: a.N, AttemptID: a.Ref, Status: string(runner.StatusUnknown), ErrorCode: string(runner.CodeUnknownOutcome)}
		}
		if err := j.append(rec); err != nil {
			return err
		}
	}
	return nil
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
	// RetryOn retries ONLY non-ok attempts whose status and error code it confirms as a
	// protocol failure (e.g. malformed_json); any other non-ok attempt (transport, unknown, ...)
	// still ends the task. Ignored when RetryNonOK is set. Nil: no non-ok retry.
	RetryOn func(status runner.Status, code runner.ErrorCode) bool
}

// retriable reports whether a finished non-ok attempt may be followed by another attempt.
func (t CallTask) retriable(a AttemptView) bool {
	if t.RetryNonOK {
		return true
	}
	return t.RetryOn != nil && a.Finished && a.Status != runner.StatusOK && t.RetryOn(a.Status, runner.ErrorCode(a.ErrorCode))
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
	if err := e.reconcile(j); err != nil {
		return rep, err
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
			if err := j.append(jrec{Type: "stop", Task: t.ID, Reason: stopped, Identity: t.Identity}); err != nil {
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
			if last := v.Attempts[used-1]; last.Status != runner.StatusOK && !t.retriable(last) {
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
			v := j.Task(t.ID)
			if v == nil || len(v.Attempts) == 0 || !t.retriable(v.Attempts[len(v.Attempts)-1]) {
				return "", nil
			}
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
	// A reservation that already exists without a journal attempt is a crash between reserve and
	// started (or an intent-less legacy journal): keep the hold/call counted, consume this attempt
	// as an explicit unknown outcome and never re-dispatch it.
	tot, terr := e.Ledger.Totals()
	if terr != nil {
		return false, false, false, "", terr
	}
	if tot.UsedID(rid) {
		for _, rec := range []jrec{
			{Type: "intent", Task: t.ID, Attempt: n, AttemptID: aid, Identity: t.Identity, Fingerprint: fp},
			{Type: "finished", Task: t.ID, Attempt: n, AttemptID: aid, Status: string(runner.StatusUnknown), ErrorCode: string(runner.CodeUnknownOutcome)},
		} {
			if err := j.append(rec); err != nil {
				return false, false, false, "", err
			}
		}
		return true, false, false, "", nil
	}
	// Durable intent BEFORE the ledger reservation: a crash in between leaves an attempt that
	// reopening turns into an unknown outcome instead of a dead "reservation id already used".
	if err := j.append(jrec{Type: "intent", Task: t.ID, Attempt: n, AttemptID: aid, Identity: t.Identity, Fingerprint: fp}); err != nil {
		return false, false, false, "", err
	}
	voidIntent := func() error { return j.append(jrec{Type: "void", Task: t.ID, Attempt: n, AttemptID: aid}) }
	if e.sub() {
		if err := e.Ledger.StartSubscriptionCall(res, e.MaxCalls); err != nil {
			if errors.Is(err, artifact.ErrCallCap) {
				return false, false, false, StopReasonCallCap, voidIntent()
			}
			return false, false, false, "", err
		}
	} else {
		in := int64(len(req.Instructions) + len(req.Input) + len(req.Schema) + 1024)
		if res.Amount, err = e.Price.WorstCase(e.PriceKey, in, int64(req.Limits.MaxOutputTokens)); err != nil {
			if verr := voidIntent(); verr != nil {
				return false, false, false, "", verr
			}
			return false, false, false, "", err
		}
		if e.StageCap > 0 {
			err = e.Ledger.ReserveStage(res, e.Ceiling, e.StageCap)
		} else {
			err = e.Ledger.Reserve(res, e.Ceiling)
		}
		if err != nil {
			if errors.Is(err, artifact.ErrCeiling) {
				return false, false, false, StopReasonBudget, voidIntent()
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
		ElapsedMS: elapsed, InTokens: result.Usage.InputTokens, OutTokens: result.Usage.OutputTokens, Reasoning: result.Usage.ReasoningTokens}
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
	if _, _, _, err := j.replay(b); err != nil {
		return nil, fmt.Errorf("pilotrun: journal %s is corrupt: %w", dir, err)
	}
	for id, t := range j.tasks {
		j.tasks[id] = visible(t)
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
