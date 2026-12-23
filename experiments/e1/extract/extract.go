package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

// Options configures Run.
type Options struct {
	ExportDir   string
	RunDir      string
	FreezePath  string
	Arm         string // "A" or "B"
	AllowHosted bool
	Concurrency int
	RunID       string // optional; default derived from freeze, export and arm
	// Backend overrides the backend built from the runner settings (tests, injected clients).
	Backend runner.Backend
	// RunnerOptions are passed to runner/config.New when Backend is nil.
	RunnerOptions runnerconfig.Options
	Now           func() time.Time
	// Backoff is the wait before retrying a task after a 408/409/429/5xx, transport or unknown
	// outcome: the k-th wait of a task uses Backoff[min(k, len-1)]. Default 10s, 30s, 90s.
	Backoff []time.Duration
	// RetryNonRetryable lets a resume retry tasks whose last attempt failed with a
	// non-retryable code (e.g. HTTP 400) after an external fix. It is recorded in diagnostics.
	RetryNonRetryable bool

	// Opt-in hooks for wrapped callers (the LongMemEval pilot). With all four zero the frozen E1
	// behaviour, request bytes, identities and resume checks are byte-identical.
	//
	// InputWrap maps the frozen wire input to the exact Input sent to the runner (it must be a
	// pure, deterministic function). WrapperID names it; it is required with InputWrap, is hashed
	// into the default run id (so task ids, attempt ids and request identities differ from an
	// unwrapped run) and an explicit RunID is refused together with it.
	InputWrap func(wire []byte) []byte
	WrapperID string
	// StageCap (> 0) lowers the run's local USD ceiling, atomically with the
	// ceiling check (Ledger.ReserveStage). Metered billing only.
	StageCap artifact.Money
	// Gate, when set, is entered before the reservation of every attempt and the returned
	// release func runs after the runner call has settled; it bounds active calls across stages.
	Gate func(ctx context.Context) (release func(), err error)
}

// DefaultBackoff is used when Options.Backoff is nil.
var DefaultBackoff = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}

// Report counts what one invocation did. It never contains record text.
type Report struct {
	RunID            string
	Tasks            int
	AlreadyAccepted  int
	StoppedNonRetry  int // tasks left alone because their last attempt failed non-retryably
	Exhausted        int // tasks that used all attempts without an ok
	Attempted        int
	OK               int
	Failed           int
	Unknown          int
	Cancelled        int
	ResolvedDangling int
	BudgetBlocked    bool
	NotDispatched    int
	TornTail         *artifact.TornTail
}

// ErrBudget is returned (alongside a Report) when the local budget refused a reservation.
var ErrBudget = artifact.ErrCeiling

type task struct {
	id, segmentID, replicate string
	seg                      artifact.ExportSegment
	ctx                      artifact.ExportContext
}

type engine struct {
	o       Options
	fz      *LoadedFreeze
	ex      *artifact.Export
	be      runner.Backend
	profile runner.Profile
	run     artifact.RunFile
	journal *artifact.WorkDB
	sub     bool // subscription billing (backend kind ends in "-cli")
	now     func() time.Time
	rep     Report
	mu      sync.Mutex // guards rep
	aliases map[string]map[string]artifact.Alias
	aliasMu sync.Mutex
	diagMu  sync.Mutex
}

// Run executes (or resumes) an extraction run for one arm.
func Run(ctx context.Context, o Options) (*Report, error) {
	if o.Arm != "A" && o.Arm != "B" {
		return nil, errors.New("extract: arm must be A or B")
	}
	if o.Concurrency < 1 {
		o.Concurrency = 1
	}
	if (o.InputWrap == nil) != (o.WrapperID == "") {
		return nil, errors.New("extract: InputWrap and WrapperID must be set together")
	}
	if o.WrapperID != "" && o.RunID != "" {
		return nil, errors.New("extract: a wrapped run derives its run id; RunID must be empty")
	}
	if err := artifact.CheckWorkDirectory(o.RunDir); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(o.RunDir, artifact.RunName)); err == nil {
		if st, err := os.Lstat(filepath.Join(o.RunDir, artifact.WorkDBName)); err != nil || st.Size() == 0 {
			return nil, artifact.ErrFinancialProtocol
		}
	}
	fz, err := LoadFreeze(o.FreezePath)
	if err != nil {
		return nil, err
	}
	if fz.FinancialProtocol != artifact.FinancialProtocol {
		return nil, artifact.ErrFinancialProtocol
	}
	ex, err := artifact.ReadExport(o.ExportDir)
	if err != nil {
		return nil, err
	}
	if ex.Manifest.InputFormat.SHA256 != FrozenInputFormatSHA256 || ex.Manifest.InputFormat.SHA256 != fz.InputFormat.SHA256 {
		return nil, errors.New("extract: export input format differs from the frozen input format")
	}
	e := &engine{o: o, fz: fz, ex: ex, now: o.Now, aliases: map[string]map[string]artifact.Alias{}}
	if e.now == nil {
		e.now = time.Now
	}
	// The settings are the exact bytes whose sha256 LoadFreeze verified; the file is never
	// re-read. The billed price key must name the configured route and model.
	var settings runnerconfig.Settings
	if o.Backend == nil {
		if settings, err = runnerconfig.Parse(fz.Settings); err != nil {
			return nil, err
		}
		if settings.Hosted() && !o.AllowHosted {
			return nil, fmt.Errorf("%w; pass AllowHosted (--allow-hosted) to send text there", runnerconfig.ErrHosted)
		}
	} else {
		d := json.NewDecoder(bytes.NewReader(fz.Settings))
		d.DisallowUnknownFields()
		if err := d.Decode(&settings); err != nil {
			return nil, errors.New("extract: runner settings are not decodable")
		}
	}
	if err := bindPriceKey(fz.PriceKey, settings); err != nil {
		return nil, err
	}
	if e.be = o.Backend; e.be == nil {
		ro := o.RunnerOptions
		ro.AllowHosted = o.AllowHosted
		if e.be, err = runnerconfig.New(settings, ro); err != nil {
			return nil, err
		}
	} else if e.be.Profile().Model != settings.Model {
		return nil, errors.New("extract: backend model differs from the pinned runner settings")
	}
	e.profile = e.be.Profile()
	e.sub = strings.HasSuffix(e.profile.Kind, "-cli")

	// Immutable run descriptor.
	runID := o.RunID
	if runID == "" {
		h, _ := artifact.HashArray("e1-run-id/1", fz.SHA256, ex.ManifestSHA256, o.Arm)
		if o.WrapperID != "" {
			h, _ = artifact.HashArray("e1-run-id/1+wrapper", fz.SHA256, ex.ManifestSHA256, o.Arm, o.WrapperID)
		}
		runID = h[:32]
	}
	want := artifact.RunFile{FinancialProtocol: artifact.FinancialProtocol, Schema: artifact.RunSchema, RunID: runID, FreezeSHA256: fz.SHA256, ExportManifestSHA256: ex.ManifestSHA256}
	for _, c := range ex.Manifest.Contexts {
		for _, s := range c.Segments {
			want.Schedule = append(want.Schedule, artifact.ScheduleEntry{SegmentID: s.SegmentID, Arm: o.Arm, ReplicateIDs: fz.replicates(s.SegmentID)})
		}
	}
	for _, r := range fz.Replication {
		if _, _, ok := ex.Segment(r.SegmentID); !ok {
			return nil, fmt.Errorf("extract: freeze replicates unknown segment %q", r.SegmentID)
		}
	}
	if artifact.RunExists(o.RunDir) {
		have, err := artifact.ReadRun(o.RunDir)
		if err != nil {
			return nil, err
		}
		if err := have.Matches(want); err != nil {
			return nil, err
		}
	} else {
		if _, err := os.Lstat(filepath.Join(o.RunDir, artifact.JournalName)); err == nil {
			return nil, errors.New("extract: run directory has a journal but no RUN.json")
		}
		if err := artifact.WriteRun(o.RunDir, want); err != nil {
			return nil, err
		}
	}
	e.run = want
	e.rep.RunID = runID

	cap := fz.Ceiling
	if o.StageCap > 0 && o.StageCap < cap {
		cap = o.StageCap
	}
	billing := money.BillingMetered
	if e.sub {
		billing = money.BillingSubscription
	}
	e.journal, err = artifact.OpenWorkDB(o.RunDir, artifact.WorkBudget{Protocol: artifact.FinancialProtocol, RunID: runID, Stage: fz.Stage, PriceTable: fz.PriceSHA256, Billing: billing, Cap: cap, CallsCap: fz.Budget.SubscriptionMaxCallsPerStage})
	if err != nil {
		return nil, err
	}
	defer e.journal.Close()
	st, err := artifact.ReadJournal(o.RunDir)
	if err != nil {
		return nil, err
	}
	if err := e.resolveDangling(st); err != nil {
		return nil, err
	}
	if st, err = artifact.ReadJournal(o.RunDir); err != nil {
		return nil, err
	}

	var tasks []task
	for _, c := range ex.Manifest.Contexts {
		for _, s := range c.Segments {
			for _, rep := range fz.replicates(s.SegmentID) {
				id, err := e.taskID(s, rep)
				if err != nil {
					return nil, err
				}
				tasks = append(tasks, task{id: id, segmentID: s.SegmentID, replicate: rep, seg: s, ctx: c})
			}
		}
	}
	e.rep.Tasks = len(tasks)
	// An accepted result must still be intact; a damaged one is an error, never a new sample.
	for _, t := range tasks {
		if ts := st.Tasks[t.id]; ts != nil && ts.Accepted != "" {
			if _, err := st.LoadAccepted(o.RunDir, t.id); err != nil {
				rep := e.rep
				return &rep, fmt.Errorf("extract: accepted result of segment %q replicate %q is not intact: %w", t.segmentID, t.replicate, err)
			}
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
		ch       = make(chan task)
	)
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err; cancel() })
	}
	for i := 0; i < o.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range ch {
				if err := e.runTask(ctx, t, st.Tasks[t.id]); err != nil {
					if errors.Is(err, artifact.ErrCeiling) || errors.Is(err, artifact.ErrCallCap) {
						e.mu.Lock()
						e.rep.BudgetBlocked = true
						e.mu.Unlock()
					}
					fail(err)
				}
			}
		}()
	}
feed:
	for i, t := range tasks {
		select {
		case ch <- t:
		case <-ctx.Done():
			e.mu.Lock()
			e.rep.NotDispatched += len(tasks) - i
			e.mu.Unlock()
			break feed
		}
	}
	close(ch)
	wg.Wait()
	rep := e.rep
	if firstErr != nil {
		return &rep, firstErr
	}
	return &rep, ctx.Err()
}

func (e *engine) taskID(s artifact.ExportSegment, replicate string) (string, error) {
	sys := e.fz.Instructions(e.o.Arm)
	return artifact.TaskID(artifact.TaskIDParts{
		RunID: e.run.RunID, FreezeSHA256: e.fz.SHA256, SnapshotID: e.ex.Manifest.SnapshotID,
		SourceSnapshotSHA256: e.ex.Manifest.SourceSnapshotSHA256, Arm: e.o.Arm, SegmentID: s.SegmentID, ReplicateID: replicate,
		WireInputSHA256: s.WireInputSHA256, PromptSHA256: artifact.SHA256Hex([]byte(sys)),
		SchemaSHA256: artifact.SHA256Hex(e.fz.Schema), InputFormatSHA256: e.ex.Manifest.InputFormat.SHA256})
}

func (e *engine) attemptID(taskID string, n int) (string, error) {
	return artifact.HashArray("e1-attempt/1", taskID, n)
}

func (e *engine) resolveDangling(st *artifact.JournalState) error {
	for _, a := range st.Dangling() {
		f := artifact.AttemptFinished{
			AttemptID: a.AttemptID, Status: runner.StatusUnknown, ErrorCode: string(runner.CodeUnknownOutcome),
			Detail: artifact.DetailUnresolvedAfterRestart, RunnerUsage: runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}},
			Provider: e.fz.Provider(), Model: e.fz.Model(),
			Cost: unknownCost(e.fz, artifact.DetailUnresolvedAfterRestart),
		}
		f.Schema, f.Type = artifact.JournalSchema, artifact.TypeAttemptFinished
		if err := e.journal.Finish(a.AttemptID, f, artifact.WorkCost{}); err != nil {
			return err
		}
		e.rep.ResolvedDangling++
		e.rep.Unknown++
	}
	return nil
}

func unknownCost(fz *LoadedFreeze, reason string) artifact.CostRecord {
	return artifact.CostRecord{PriceTableSHA256: fz.PriceSHA256, UnknownReason: &reason}
}

func (e *engine) segmentAliases(s artifact.ExportSegment) (map[string]artifact.Alias, error) {
	e.aliasMu.Lock()
	defer e.aliasMu.Unlock()
	if m, ok := e.aliases[s.SegmentID]; ok {
		return m, nil
	}
	als, err := e.ex.Aliases(s)
	if err != nil {
		return nil, err
	}
	m := make(map[string]artifact.Alias, len(als))
	for _, a := range als {
		m[a.Alias] = a
	}
	e.aliases[s.SegmentID] = m
	return m, nil
}

// runTask runs attempts for one task until an ok, the attempt limit, a non-retryable failure
// or cancellation. It returns an error only for fatal conditions (I/O, journal, budget).
func (e *engine) runTask(ctx context.Context, t task, ts *artifact.TaskState) error {
	used := 0
	var resumed *artifact.AttemptFinished
	if ts != nil {
		if ts.Accepted != "" {
			e.count(func(r *Report) { r.AlreadyAccepted++ })
			return nil
		}
		used = len(ts.Started)
		if used > 0 {
			if f, ok := ts.Finished[ts.Started[used-1].AttemptID]; ok {
				resumed = &f
			}
		}
	}
	max := e.fz.AttemptPolicy.MaxAttemptsPerTask
	if used >= max {
		e.count(func(r *Report) { r.Exhausted++ })
		return nil
	}
	waits := 0
	if resumed != nil {
		// Reapply the retry policy to what the journal recorded before dispatching anything.
		out := outcomeOf(*resumed)
		retry, backoff := classify(out)
		if out.status == runner.StatusCancelled {
			retry, backoff = true, false // a stop by the operator is not a verdict on the task
		}
		if !retry {
			if !e.o.RetryNonRetryable {
				e.count(func(r *Report) { r.StoppedNonRetry++ })
				return nil
			}
			e.diag(map[string]any{"type": "retry_nonretryable_override", "task_id": t.id, "attempt_id": out.attemptID,
				"error_code": string(out.code), "http_status": out.http})
		}
		waits = countBackoffs(ts) // the schedule ordinal survives non-backoff outcomes and restarts
		if backoff {
			if remaining := e.cooldown(*resumed, ts.Started[used-1], waits-1); remaining > 0 {
				if err := e.sleep(ctx, t, out, remaining); err != nil {
					e.count(func(r *Report) { r.NotDispatched++ })
					return nil
				}
			}
		}
	}
	wire, err := e.ex.WireInput(t.seg)
	if err != nil {
		return err
	}
	if e.o.InputWrap != nil {
		wire = e.o.InputWrap(append([]byte(nil), wire...))
	}
	for ; used < max; used++ {
		if ctx.Err() != nil {
			e.count(func(r *Report) { r.NotDispatched++ })
			return nil
		}
		out, err := e.attempt(ctx, t, wire, used)
		if err != nil {
			return err
		}
		retry, backoff := classify(out)
		if out.status == runner.StatusOK || !retry {
			return nil
		}
		if backoff && used+1 < max {
			if err := e.sleep(ctx, t, out, e.backoff(waits)); err != nil {
				e.count(func(r *Report) { r.NotDispatched++ })
				return nil
			}
			waits++
		}
	}
	e.count(func(r *Report) { r.Exhausted++ })
	return nil
}

// outcome is what the retry policy needs to know about a finished attempt.
type outcome struct {
	status    runner.Status
	code      runner.ErrorCode
	http      int
	attemptID string
}

// classify decides whether a task may be retried after a non-ok attempt and whether to back
// off first. 4xx other than 408/409/429 and deterministic request errors are not retried.
func classify(o outcome) (retry, backoff bool) {
	switch {
	case o.status == runner.StatusCancelled:
		return false, false
	case o.code == runner.CodeInvalidRequest || o.code == runner.CodeUnsupported:
		return false, false
	case o.http >= 400:
		if o.http == 408 || o.http == 409 || o.http == 429 || o.http >= 500 {
			return true, true
		}
		return false, false
	case o.status == runner.StatusUnknown || o.code == runner.CodeTransport:
		return true, true
	}
	return true, false
}

func (e *engine) backoff(k int) time.Duration {
	sched := e.o.Backoff
	if sched == nil {
		sched = DefaultBackoff
	}
	if len(sched) == 0 {
		return 0
	}
	return sched[min(k, len(sched)-1)]
}

func outcomeOf(f artifact.AttemptFinished) outcome {
	o := outcome{status: f.Status, code: runner.ErrorCode(f.ErrorCode), attemptID: f.AttemptID}
	if f.HTTPStatus != nil {
		o.http = *f.HTTPStatus
	}
	return o
}

// countBackoffs counts all finished attempts of a task that called for a backoff: the live
// loop and a resume both derive the wait ordinal from it, so an intervening non-backoff failure
// does not reset the schedule.
func countBackoffs(ts *artifact.TaskState) int {
	n := 0
	for _, st := range ts.Started {
		if f, ok := ts.Finished[st.AttemptID]; ok {
			if _, b := classify(outcomeOf(f)); b {
				n++
			}
		}
	}
	return n
}

// cooldown is the part of the backoff owed after the last recorded attempt that has not yet
// elapsed, derived from the journal (start time plus elapsed time).
func (e *engine) cooldown(f artifact.AttemptFinished, st artifact.AttemptStarted, k int) time.Duration {
	started, err := time.Parse(time.RFC3339, st.StartedAt)
	if err != nil || k < 0 {
		return 0
	}
	end := started.Add(time.Duration(f.ElapsedMS) * time.Millisecond)
	return e.backoff(k) - e.now().Sub(end)
}

// diag appends one row to diagnostics.jsonl (bounded fields, no text).
func (e *engine) diag(fields map[string]any) {
	fields["schema"] = artifact.JournalSchema
	row, err := artifact.JSONLine(fields)
	if err != nil {
		return
	}
	e.diagMu.Lock()
	defer e.diagMu.Unlock()
	f, err := os.OpenFile(filepath.Join(e.o.RunDir, artifact.DiagName), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, artifact.FileMode)
	if err != nil {
		return
	}
	_, _ = f.Write(row)
	_ = f.Sync()
	f.Close()
}

// sleep waits d (interruptible) and logs the wait in diagnostics.jsonl.
func (e *engine) sleep(ctx context.Context, t task, o outcome, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	e.diag(map[string]any{"type": "retry_backoff", "task_id": t.id, "attempt_id": o.attemptID,
		"error_code": string(o.code), "http_status": o.http, "wait_ms": d.Milliseconds()})
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bindPriceKey requires the billed price key to name the configured route and model.
func bindPriceKey(key string, s runnerconfig.Settings) error {
	provider := ""
	switch s.Provider {
	case "openai-compatible":
		if u, err := url.Parse(s.BaseURL); err == nil && u.Hostname() == "api.openai.com" {
			provider = "openai"
		}
	case runnerconfig.ProviderClaudeCLI:
		provider = "anthropic"
	case runnerconfig.ProviderCodexCLI:
		provider = "openai"
	}
	if provider == "" || s.Model == "" {
		return errors.New("extract: cannot derive a price provider from the runner settings (unsupported provider or endpoint)")
	}
	if key != provider+"/"+s.Model {
		return fmt.Errorf("extract: price_key %q does not match the configured route %q", key, provider+"/"+s.Model)
	}
	return nil
}

func (e *engine) count(f func(*Report)) {
	e.mu.Lock()
	f(&e.rep)
	e.mu.Unlock()
}

// worstCase bounds the cost of a call before dispatch: input tokens <= UTF-8 bytes of system,
// user and schema plus a framing allowance; output = max_output_tokens.
func (e *engine) worstCase(req runner.Request) (artifact.Money, error) {
	in := int64(len(req.Instructions) + len(req.Input) + len(req.Schema) + 1024)
	return e.fz.PriceTable.WorstCase(e.fz.PriceKey, in, int64(req.Limits.MaxOutputTokens))
}

func (e *engine) attempt(ctx context.Context, t task, wire []byte, n int) (outcome, error) {
	fz := e.fz
	attemptID, err := e.attemptID(t.id, n)
	if err != nil {
		return outcome{}, err
	}
	maxOut := fz.Limits.MaxOutputTokens
	if e.sub {
		maxOut = 0 // CLI backends cannot enforce an output-token limit; subscription calls reserve no USD
	}
	req := runner.Request{
		TaskID: t.id, AttemptID: attemptID, Instructions: fz.Instructions(e.o.Arm), Input: string(wire), Schema: fz.Schema,
		Labels: map[string]string{"stage": fz.Stage, "arm": e.o.Arm},
		Limits: runner.Limits{MaxInputBytes: max(runner.DefaultMaxInputBytes, len(wire)+1), MaxOutputBytes: 32 << 10, MaxOutputTokens: maxOut},
	}
	fp, err := runner.Fingerprint(req, e.profile)
	if err != nil {
		return outcome{}, fmt.Errorf("extract: request invalid before dispatch: %w", err)
	}
	reqSHA, _ := artifact.HashArray("e1-request/1", artifact.SHA256Hex([]byte(req.Instructions)), artifact.SHA256Hex(wire),
		artifact.SHA256Hex(fz.Schema), req.Limits.MaxInputBytes, req.Limits.MaxOutputBytes, req.Limits.MaxOutputTokens, fz.Limits.TimeoutMS)
	if e.o.Gate != nil {
		release, gerr := e.o.Gate(ctx)
		if gerr != nil {
			return outcome{}, gerr
		}
		defer release()
	}
	var reserve artifact.Money
	if !e.sub {
		reserve, err = e.worstCase(req)
		if err != nil {
			return outcome{}, err
		}
	}
	cfg := artifact.SHA256Hex(fz.Settings)
	started := artifact.AttemptStarted{Schema: artifact.JournalSchema, Type: artifact.TypeAttemptStarted, TaskID: t.id, AttemptID: attemptID, Arm: e.o.Arm, ReplicateID: t.replicate, SegmentID: t.segmentID, BackendProfileID: fz.BackendProfileID, ConfigSHA256: cfg, RequestSHA256: reqSHA, Fingerprint: fp, StartedAt: e.now().UTC().Format(time.RFC3339)}
	if err = started.Validate(); err != nil {
		return outcome{}, err
	}
	if err = e.journal.Start(t.id, attemptID, reserve, started); err != nil {
		return outcome{}, err
	}
	e.count(func(r *Report) { r.Attempted++ })

	cctx, cancel := context.WithTimeout(ctx, time.Duration(fz.Limits.TimeoutMS)*time.Millisecond)
	start := time.Now()
	result, runErr := runner.Run(cctx, e.be, req)
	cancel()
	elapsed := time.Since(start).Milliseconds()

	fin := artifact.AttemptFinished{AttemptID: attemptID, Status: result.Status, ErrorCode: string(result.ErrorCode), RunnerUsage: result.Usage,
		Provider: fz.Provider(), Model: fz.Model(), ActualModel: result.Backend.ActualModel, ElapsedMS: elapsed}
	if h := result.Diagnostics.HTTPStatus; h >= 100 && h <= 599 {
		fin.HTTPStatus = &h
	}
	fin.DiagnosticDetail = result.Diagnostics.Detail
	if runErr != nil && fin.ErrorCode == "" {
		fin.Status, fin.ErrorCode = runner.StatusFailed, string(runner.CodeInvalidRequest)
	}
	if result.Status == runner.StatusOK {
		fin.Result, err = e.publish(t, attemptID, result, wire)
		if err != nil {
			return outcome{}, err
		}
	}
	fin.Cost = e.cost(result)
	fin.Schema, fin.Type = artifact.JournalSchema, artifact.TypeAttemptFinished
	if fin.Result != nil && fin.Result.Rejected == nil {
		fin.Result.Rejected = []artifact.Rejection{}
	}
	if err = fin.Validate(); err != nil {
		return outcome{}, err
	}
	acct := e.journal.Finish(attemptID, fin, artifact.WorkAccounting(fin.Cost, result, e.sub))
	if acct != nil && !errors.Is(acct, artifact.ErrBoundBreach) {
		e.diag(map[string]any{"type": "accounting_error", "attempt_id": attemptID, "error": "work/accounting commit failed"})
		return outcome{}, fmt.Errorf("work/accounting commit failed; attempt remains unresolved: %w", acct)
	}

	e.count(func(r *Report) {
		switch fin.Status {
		case runner.StatusOK:
			r.OK++
		case runner.StatusFailed:
			r.Failed++
		case runner.StatusCancelled:
			r.Cancelled++
		default:
			r.Unknown++
		}
	})
	if acct != nil {
		// A breached bound is already committed; preserve the truth and stop admission.
		e.diag(map[string]any{"type": "accounting_error", "attempt_id": attemptID, "error": "known cost exceeded its reservation"})
		return outcomeOf(fin), fmt.Errorf("extract: known cost exceeded its reservation for attempt %s was recorded: %w", attemptID, acct)
	}
	return outcomeOf(fin), nil
}

// cost preserves the pinned price calculation; the work DB commits its accounting.
func (e *engine) cost(r runner.Result) artifact.CostRecord {
	if e.sub {
		return unknownCost(e.fz, "subscription_billing")
	}
	if r.Usage.ProviderRequests != nil && *r.Usage.ProviderRequests == 0 {
		z := artifact.Money(0).String()
		return artifact.CostRecord{DerivedUSD: &z, PriceTableSHA256: e.fz.PriceSHA256, BillableBuckets: &artifact.BillableBuckets{Tier: "standard"}}
	}
	return artifact.DeriveCost(e.fz.PriceTable, e.fz.PriceSHA256, e.fz.PriceKey, r.Usage)
}

// publish admits the response and writes output, records and provenance (fsynced) before the
// terminal row can be written.
func (e *engine) publish(t task, attemptID string, r runner.Result, _ []byte) (*artifact.AttemptResult, error) {
	aliases, err := e.segmentAliases(t.seg)
	if err != nil {
		return nil, err
	}
	meta := TaskMeta{TaskID: t.id, AttemptID: attemptID, Arm: e.o.Arm, ReplicateID: t.replicate,
		SnapshotID: e.ex.Manifest.SnapshotID, ContextID: t.ctx.ContextID, SegmentID: t.segmentID}
	adm, err := Admit(r.Payload, meta, aliases, e.ex.Canonical)
	if err != nil {
		return nil, err
	}
	rb, err := artifact.EncodeRecords(adm.Records)
	if err != nil {
		return nil, err
	}
	pb, err := artifact.EncodeProvenance(adm.Provenance)
	if err != nil {
		return nil, err
	}
	dir := artifact.AttemptDir(attemptID)
	for name, b := range map[string][]byte{"output.json": r.Payload, "records.jsonl": rb, "provenance.jsonl": pb} {
		if err := artifact.WriteFileSync(filepath.Join(e.o.RunDir, filepath.FromSlash(dir), name), b); err != nil {
			return nil, err
		}
	}
	return &artifact.AttemptResult{
		OutputRef: dir + "/output.json", OutputSHA256: artifact.SHA256Hex(r.Payload),
		RecordsRef: dir + "/records.jsonl", RecordsSHA256: artifact.SHA256Hex(rb),
		ProvenanceRef: dir + "/provenance.jsonl", ProvenanceSHA256: artifact.SHA256Hex(pb),
		Admitted: len(adm.Records), Rejected: adm.Rejected, Flagged: adm.Flagged}, nil
}
