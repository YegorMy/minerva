package answerexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/harness"
	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

// DefaultBackoff is used when Options.Backoff is nil.
var DefaultBackoff = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}

type engine struct {
	o               Options
	run             RunFile
	plan            Plan
	byKey           map[harness.CaseKey]Task
	be              runner.Backend
	profile         runner.Profile
	table           *artifact.PriceTable
	ceiling         artifact.Money
	jr              *artifact.WorkDB
	sub             bool
	now             func() time.Time
	mu              sync.Mutex
	rep             Report
	diagMu          sync.Mutex
	provider, model string
}

func (e *engine) count(f func(*Report)) { e.mu.Lock(); f(&e.rep); e.mu.Unlock() }

// bindPriceKey requires the billed price key to name the configured route and model.
func bindPriceKey(key string, s runnerconfig.Settings) error {
	provider := ""
	switch s.Provider {
	case runnerconfig.ProviderOpenAICompatible:
		if u, err := url.Parse(s.BaseURL); err == nil && u.Hostname() == "api.openai.com" {
			provider = "openai"
		}
	case runnerconfig.ProviderClaudeCLI:
		provider = "anthropic"
	case runnerconfig.ProviderCodexCLI:
		provider = "openai"
	}
	if provider == "" || s.Model == "" {
		return errors.New("answerexec: cannot derive a price provider from the runner settings (unsupported provider or endpoint)")
	}
	if key != provider+"/"+s.Model {
		return fmt.Errorf("answerexec: price_key %q does not match the configured route %q", key, provider+"/"+s.Model)
	}
	return nil
}

// Run executes or resumes the plan. It writes the immutable run descriptor and plan on
// first use, refuses any mismatch on resume (ErrPlanMismatch), resolves attempts left
// dangling by a crash as unknown/unresolved_after_restart (their reservation is kept),
// verifies every accepted answer before dispatching anything, and then runs the remaining
// tasks with bounded concurrency. Ledger errors are fatal only after the model result is
// durable. It returns the Report even when it returns an error.
func Run(ctx context.Context, o Options) (*Report, error) {
	applyDefaults(&o)
	if err := checkOptions(o); err != nil {
		return nil, err
	}
	if o.FinancialProtocol != artifact.FinancialProtocol {
		return nil, artifact.ErrFinancialProtocol
	}
	if err := artifact.CheckWorkDirectory(o.RunDir); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(o.RunDir, RunName)); err == nil {
		if st, err := os.Lstat(filepath.Join(o.RunDir, artifact.WorkDBName)); err != nil || st.Size() == 0 {
			return nil, artifact.ErrFinancialProtocol
		}
	}

	ceiling, err := artifact.ParseMoney(o.CeilingUSD)
	if err != nil {
		return nil, errors.New("answerexec: bad ceiling_usd")
	}
	table, _, err := artifact.ReadPriceTable(o.PriceTable)
	if err != nil {
		return nil, err
	}
	// Settings: the exact hashed bytes.
	var settings runnerconfig.Settings
	if o.Backend == nil {
		if settings, err = runnerconfig.Parse(o.RunnerSettings); err != nil {
			return nil, err
		}
		if settings.Hosted() && !o.AllowHosted {
			return nil, fmt.Errorf("%w; pass AllowHosted to send text there", runnerconfig.ErrHosted)
		}
	} else if settings, err = lenientSettings(o.RunnerSettings); err != nil {
		return nil, err
	}
	if err := bindPriceKey(o.PriceKey, settings); err != nil {
		return nil, err
	}
	e := &engine{o: o, table: table, ceiling: ceiling, now: o.Now, byKey: map[harness.CaseKey]Task{}}
	if e.now == nil {
		e.now = time.Now
	}
	if e.be = o.Backend; e.be == nil {
		ro := o.RunnerOptions
		ro.AllowHosted = o.AllowHosted
		if e.be, err = runnerconfig.New(settings, ro); err != nil {
			return nil, err
		}
	}
	e.profile = e.be.Profile()
	if !profilesEqual(e.profile, o.ExpectedProfile) {
		return nil, fmt.Errorf("%w: backend profile differs from the expected profile", ErrPlanMismatch)
	}
	e.sub = strings.HasSuffix(e.profile.Kind, "-cli")
	e.provider, e.model, _ = strings.Cut(o.PriceKey, "/")

	id, err := deriveIdentity(o, e.profile)
	if err != nil {
		return nil, err
	}
	e.run, e.plan = id.run, id.plan
	planBytes := id.planBytes
	if err := writeOrCheckRun(o.RunDir, e.run, planBytes); err != nil {
		return nil, err
	}
	e.rep.RunID = e.run.RunID
	e.rep.Tasks = len(o.Tasks)
	for _, t := range o.Tasks {
		e.byKey[t.Key] = t
	}

	billing := money.BillingMetered
	if e.sub {
		billing = money.BillingSubscription
	}
	e.jr, err = artifact.OpenWorkDB(o.RunDir, artifact.WorkBudget{Protocol: artifact.FinancialProtocol, RunID: e.run.RunID, Stage: o.Stage, PriceTable: e.run.PriceTableSHA256, Billing: billing, Cap: ceiling, CallsCap: o.SubscriptionMaxCalls})
	if err != nil {
		return nil, err
	}
	defer e.jr.Close()
	st, err := readJournal(o.RunDir, defaultLimits.JournalBytes)
	if err != nil {
		return nil, err
	}
	if st.torn == nil {
		if err := checkJournal(e.run, e.plan, st); err != nil {
			return nil, err
		}
	}
	if err := e.resolveDangling(st); err != nil {
		return nil, err
	}
	if st, err = readJournal(o.RunDir, defaultLimits.JournalBytes); err != nil {
		return nil, err
	}
	// An accepted answer must still be intact and still validate; damage is an error, never a
	// new sample.
	for _, pt := range e.plan.Tasks {
		tid, _ := taskID(e.run.RunID, e.run.PlanSHA256, pt)
		if ts := st.tasks[tid]; ts != nil && ts.accepted != "" {
			var r Result
			err := fillResult(o.RunDir, defaultLimits, &r, ts)
			if err == nil {
				_, err = revalidate(o.RunDir, defaultLimits, e.profile, e.byKey[pt.key()], tid, ts)
			}
			if err != nil {
				rep := e.rep
				return &rep, fmt.Errorf("answerexec: accepted answer of %s/%s/%s is not intact: %w", pt.CaseID, pt.Arm, pt.ReplicateID, err)
			}
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		firstErr error
		once     sync.Once
		ch       = make(chan PlanTask)
	)
	fail := func(err error) { once.Do(func() { firstErr = err; cancel() }) }
	for i := 0; i < o.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pt := range ch {
				tid, _ := taskID(e.run.RunID, e.run.PlanSHA256, pt)
				if err := e.runTask(ctx, pt, tid, st.tasks[tid]); err != nil {
					if errors.Is(err, artifact.ErrCeiling) || errors.Is(err, artifact.ErrCallCap) || errors.Is(err, artifact.ErrBoundBreach) {
						e.count(func(r *Report) { r.BudgetBlocked = true })
					}
					fail(err)
				}
			}
		}()
	}
feed:
	for i, pt := range e.plan.Tasks {
		select {
		case ch <- pt:
		case <-ctx.Done():
			e.count(func(r *Report) { r.NotDispatched += len(e.plan.Tasks) - i })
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

func lenientSettings(b []byte) (runnerconfig.Settings, error) {
	var s runnerconfig.Settings
	d := newStrictDecoder(b)
	if err := d.Decode(&s); err != nil {
		return s, errors.New("answerexec: runner settings are not decodable")
	}
	return s, nil
}

func (e *engine) diag(fields map[string]any) {
	fields["schema"] = JournalSchema
	row, err := artifact.JSONLine(fields)
	if err != nil {
		return
	}
	e.diagMu.Lock()
	defer e.diagMu.Unlock()
	_ = appendDiag(e.o.RunDir, row)
}

func (e *engine) resolveDangling(st *journalState) error {
	for _, a := range st.dangling() {
		f := Finished{AttemptID: a.AttemptID, Status: stUnknown, ErrorClass: ClassUnresolvedAfterStop,
			RunnerUsage: runner.Usage{AdapterAttempts: 1, Cost: runner.Cost{Source: runner.CostUnknown}},
			Provider:    e.provider, Model: e.model, Cost: e.unknownCost(ClassUnresolvedAfterStop)}
		f.Schema, f.Type = JournalSchema, typeFinished
		if err := f.validate(); err != nil {
			return err
		}
		if err := e.jr.Finish(a.AttemptID, f, artifact.WorkCost{}); err != nil {
			return err
		}
		e.rep.ResolvedDangling++
		e.rep.Unknown++
	}
	return nil
}

func (e *engine) unknownCost(reason string) artifact.CostRecord {
	return artifact.CostRecord{PriceTableSHA256: e.run.PriceTableSHA256, UnknownReason: &reason}
}

// outcome is what the retry policy needs to know about a finished attempt.
type outcome struct {
	status string
	class  string
	http   int
	id     string
}

func outcomeOf(f Finished) outcome {
	o := outcome{status: f.Status, class: f.ErrorClass, id: f.AttemptID}
	if f.HTTPStatus != nil {
		o.http = *f.HTTPStatus
	}
	return o
}

// classify decides whether a task may be retried after a non-accepted attempt and whether to
// back off first. Protocol errors are model output defects: retried without a wait.
func classify(o outcome) (retry, backoff bool) {
	switch {
	case o.status == stCancelled:
		return false, false
	case o.status == stProtocolError:
		return true, false
	case o.class == string(runner.CodeInvalidRequest) || o.class == string(runner.CodeUnsupported):
		return false, false
	case o.http >= 400:
		if o.http == 408 || o.http == 409 || o.http == 429 || o.http >= 500 {
			return true, true
		}
		return false, false
	case o.status == stUnknown || o.class == string(runner.CodeTransport):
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

// countBackoffs counts all finished attempts of a task that called for a backoff, so the live
// loop and a resume derive the same wait ordinal.
func countBackoffs(ts *taskState) int {
	n := 0
	for _, a := range ts.started {
		if f, ok := ts.finished[a.AttemptID]; ok {
			if _, b := classify(outcomeOf(f)); b {
				n++
			}
		}
	}
	return n
}

func (e *engine) cooldown(f Finished, st Started, k int) time.Duration {
	started, err := time.Parse(time.RFC3339, st.StartedAt)
	if err != nil || k < 0 {
		return 0
	}
	return e.backoff(k) - e.now().Sub(started.Add(time.Duration(f.ElapsedMS)*time.Millisecond))
}

func (e *engine) sleep(ctx context.Context, tid string, o outcome, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	e.diag(map[string]any{"type": "retry_backoff", "task_id": tid, "attempt_id": o.id, "error_class": o.class, "http_status": o.http, "wait_ms": d.Milliseconds()})
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *engine) runTask(ctx context.Context, pt PlanTask, tid string, ts *taskState) error {
	used := 0
	var resumed *Finished
	var resumedStart Started
	if ts != nil {
		if ts.accepted != "" {
			e.count(func(r *Report) { r.AlreadyAccepted++ })
			return nil
		}
		used = len(ts.started)
		if used > 0 {
			resumedStart = ts.started[used-1]
			if f, ok := ts.finished[resumedStart.AttemptID]; ok {
				resumed = &f
			}
		}
	}
	if used >= e.o.MaxAttempts {
		e.count(func(r *Report) { r.Exhausted++ })
		return nil
	}
	waits := 0
	if resumed != nil {
		out := outcomeOf(*resumed)
		retry, backoff := classify(out)
		if out.status == stCancelled {
			retry, backoff = true, false
		}
		if !retry {
			if !e.o.RetryNonRetryable {
				e.count(func(r *Report) { r.StoppedNonRetry++ })
				return nil
			}
			e.diag(map[string]any{"type": "retry_nonretryable_override", "task_id": tid, "attempt_id": out.id, "error_class": out.class, "http_status": out.http})
		}
		waits = countBackoffs(ts)
		if backoff {
			if d := e.cooldown(*resumed, resumedStart, waits-1); d > 0 {
				if err := e.sleep(ctx, tid, out, d); err != nil {
					e.count(func(r *Report) { r.NotDispatched++ })
					return nil
				}
			}
		}
	}
	task := e.byKey[pt.key()]
	for ; used < e.o.MaxAttempts; used++ {
		if ctx.Err() != nil {
			e.count(func(r *Report) { r.NotDispatched++ })
			return nil
		}
		out, err := e.attempt(ctx, task, pt, tid, used)
		if err != nil {
			return err
		}
		retry, backoff := classify(out)
		if out.status == stAccepted || !retry {
			return nil
		}
		if backoff && used+1 < e.o.MaxAttempts {
			if err := e.sleep(ctx, tid, out, e.backoff(waits)); err != nil {
				e.count(func(r *Report) { r.NotDispatched++ })
				return nil
			}
			waits++
		}
	}
	e.count(func(r *Report) { r.Exhausted++ })
	return nil
}

func (e *engine) worstCase(req runner.Request) (artifact.Money, error) {
	in := int64(len(req.Instructions) + len(req.Input) + len(req.Schema) + 1024)
	return e.table.WorstCase(e.o.PriceKey, in, int64(req.Limits.MaxOutputTokens))
}

func (e *engine) attempt(ctx context.Context, task Task, pt PlanTask, tid string, n int) (outcome, error) {
	aid, err := attemptID(tid, n)
	if err != nil {
		return outcome{}, err
	}
	prep, err := harness.PrepareAnswer(harness.AnswerOptions{TaskID: tid, AttemptID: aid, Question: task.Question, Packed: task.Packed,
		Profile: e.profile, Current: task.Current, ContextIDs: task.ContextIDs})
	if err != nil {
		return outcome{}, fmt.Errorf("answerexec: prepare failed for %s/%s/%s: %w", pt.CaseID, pt.Arm, pt.ReplicateID, err)
	}
	req := prep.Request()
	fp, err := runner.Fingerprint(req, e.profile)
	if err != nil {
		return outcome{}, err
	}
	if fp != pt.Fingerprint || prep.PayloadSHA256() != pt.PayloadSHA256 {
		return outcome{}, fmt.Errorf("%w: prepared request differs from the plan", ErrPlanMismatch)
	}
	reqSHA := requestSHA(req)
	if reqSHA != pt.RequestSHA256 {
		return outcome{}, fmt.Errorf("%w: prepared request differs from the plan", ErrPlanMismatch)
	}
	var reserve artifact.Money
	if !e.sub {
		reserve, err = e.worstCase(req)
		if err != nil {
			return outcome{}, err
		}
	}
	started := Started{Schema: JournalSchema, Type: typeStarted, TaskID: tid, AttemptID: aid, CaseID: pt.CaseID, Arm: pt.Arm, ReplicateID: pt.ReplicateID, Fingerprint: fp, RequestSHA256: reqSHA, PayloadSHA256: pt.PayloadSHA256, ConfigSHA256: e.run.SettingsSHA256, StartedAt: e.now().UTC().Format(time.RFC3339)}
	if err = started.validate(); err != nil {
		return outcome{}, err
	}
	if err = e.jr.Start(tid, aid, reserve, started); err != nil {
		return outcome{}, err
	}
	e.count(func(r *Report) { r.Attempted++ })

	cctx, cancel := context.WithTimeout(ctx, e.o.Timeout)
	start := time.Now()
	result, runErr := runner.Run(cctx, e.be, req)
	cancel()

	fin := Finished{AttemptID: aid, RunnerUsage: result.Usage, Provider: e.provider, Model: e.model, ActualModel: result.Backend.ActualModel,
		ElapsedMS: time.Since(start).Milliseconds(), DiagnosticDetail: result.Diagnostics.Detail}
	if h := result.Diagnostics.HTTPStatus; h >= 100 && h <= 599 {
		fin.HTTPStatus = &h
	}
	switch result.Status {
	case runner.StatusOK:
		out := artifact.AttemptDir(aid) + "/output.json"
		if err := artifact.WriteFileSync(filepath.Join(e.o.RunDir, filepath.FromSlash(out)), result.Payload); err != nil {
			return outcome{}, err
		}
		fin.OutputRef, fin.OutputSHA256 = out, artifact.SHA256Hex(result.Payload)
		if _, verr := prep.Validate(result, task.Current); verr == nil {
			fin.Status = stAccepted
		} else {
			fin.Status, fin.ErrorClass = stProtocolError, ClassInvalidAnswer
			if errors.Is(verr, harness.ErrDuplicateCitation) {
				fin.ErrorClass = ClassDuplicateCitation
			}
		}
	case runner.StatusFailed:
		fin.Status, fin.ErrorClass = stFailed, string(result.ErrorCode)
	case runner.StatusCancelled:
		fin.Status, fin.ErrorClass = stCancelled, string(runner.CodeCancelled)
	default:
		fin.Status, fin.ErrorClass = stUnknown, string(runner.CodeUnknownOutcome)
	}
	if runErr != nil && fin.ErrorClass == "" {
		fin.Status, fin.ErrorClass = stFailed, string(runner.CodeInvalidRequest)
	}
	fin.Cost = e.cost(result)
	fin.Schema, fin.Type = JournalSchema, typeFinished
	if err = fin.validate(); err != nil {
		return outcome{}, err
	}
	acct := e.jr.Finish(aid, fin, artifact.WorkAccounting(fin.Cost, result, e.sub))
	if acct != nil && !errors.Is(acct, artifact.ErrBoundBreach) {
		e.diag(map[string]any{"type": "accounting_error", "attempt_id": aid, "error": "work/accounting commit failed"})
		return outcome{}, fmt.Errorf("work/accounting commit failed; attempt remains unresolved: %w", acct)
	}

	e.count(func(r *Report) {
		switch fin.Status {
		case stAccepted:
			r.Accepted++
		case stProtocolError:
			r.ProtocolErrors++
		case stFailed:
			r.Failed++
		case stCancelled:
			r.Cancelled++
		default:
			r.Unknown++
		}
	})
	if acct != nil {
		e.diag(map[string]any{"type": "accounting_error", "attempt_id": aid, "error": "known cost exceeded its reservation"})
		return outcomeOf(fin), fmt.Errorf("answerexec: known cost exceeded its reservation for attempt %s was recorded: %w", aid, acct)
	}
	return outcomeOf(fin), nil
}

// cost is the pure cost record of an attempt: derived price, subscription marker or a
// confirmed zero. Unknown cost is recorded as unknown, never as zero.
func (e *engine) cost(r runner.Result) artifact.CostRecord {
	if e.sub {
		return e.unknownCost("subscription_billing")
	}
	if r.Usage.ProviderRequests != nil && *r.Usage.ProviderRequests == 0 {
		z := artifact.Money(0).String()
		return artifact.CostRecord{DerivedUSD: &z, PriceTableSHA256: e.run.PriceTableSHA256, BillableBuckets: &artifact.BillableBuckets{Tier: "standard"}}
	}
	return artifact.DeriveCost(e.table, e.run.PriceTableSHA256, e.o.PriceKey, r.Usage)
}

func newStrictDecoder(b []byte) *json.Decoder {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d
}

func profilesEqual(a, b runner.Profile) bool { return reflect.DeepEqual(a, b) }

func applyDefaults(o *Options) {
	if o.MaxAttempts == 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.Timeout == 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Concurrency < 1 {
		o.Concurrency = DefaultConcurrency
	}
}

func checkOptions(o Options) error {
	if o.FinancialProtocol == artifact.FinancialProtocol {
		if o.LedgerPath != "" {
			return errors.New("answerexec: retired LedgerPath; use a local run cap")
		}
	} else if o.FinancialProtocol != "" || o.LedgerPath == "" {
		return errors.New("answerexec: invalid financial protocol")
	}

	if o.MaxAttempts < 1 || o.MaxAttempts > 10 || o.Timeout < 0 || o.RunDir == "" || o.Stage == "" ||
		!artifact.IsSHA256(o.FreezeSHA256) || len(o.Tasks) == 0 || o.SubscriptionMaxCalls < 0 {
		return errors.New("answerexec: invalid options")
	}
	return nil
}

type identity struct {
	run       RunFile
	plan      Plan
	planBytes []byte
}

// deriveIdentity builds the run descriptor and plan from options and a profile, without any
// backend, environment or file access beyond parsing the supplied bytes. The price key must
// be in the table and bind to the configured route and model.
func deriveIdentity(o Options, profile runner.Profile) (identity, error) {
	var id identity
	ceiling, err := artifact.ParseMoney(o.CeilingUSD)
	if err != nil {
		return id, errors.New("answerexec: bad ceiling_usd")
	}
	table, tableSHA, err := artifact.ReadPriceTable(o.PriceTable)
	if err != nil {
		return id, err
	}
	if _, ok := table.Models[o.PriceKey]; !ok {
		return id, fmt.Errorf("answerexec: price_key %q is not in the price table", o.PriceKey)
	}
	settings, err := lenientSettings(o.RunnerSettings)
	if err != nil {
		return id, err
	}
	if err := bindPriceKey(o.PriceKey, settings); err != nil {
		return id, err
	}
	if id.plan, err = buildPlan(o.Tasks, profile); err != nil {
		return id, err
	}
	if id.planBytes, err = artifact.Marshal(id.plan); err != nil {
		return id, err
	}
	instr, schema := harness.AnswerProtocol()
	pSHA, err := profileSHA(profile)
	if err != nil {
		return id, err
	}
	id.run = RunFile{FinancialProtocol: o.FinancialProtocol, Schema: RunSchema, FreezeSHA256: o.FreezeSHA256, Stage: o.Stage, PlanSHA256: artifact.SHA256Hex(id.planBytes),
		SettingsSHA256: artifact.SHA256Hex(o.RunnerSettings), ProfileSHA256: pSHA, PriceTableSHA256: tableSHA, PriceKey: o.PriceKey,
		InstructionsSHA256: artifact.SHA256Hex([]byte(instr)), SchemaSHA256: artifact.SHA256Hex(schema), LedgerPath: o.LedgerPath,
		CeilingUSD: ceiling.String(), SubscriptionMaxCalls: o.SubscriptionMaxCalls, MaxAttempts: o.MaxAttempts, TimeoutMS: o.Timeout.Milliseconds(),
		Concurrency: o.Concurrency}
	sched := o.Backoff
	if sched == nil {
		sched = DefaultBackoff
	}
	for _, d := range sched {
		id.run.BackoffMS = append(id.run.BackoffMS, d.Milliseconds())
	}
	h, _ := artifact.HashArray("e1-answer-run-id/1", id.run.FreezeSHA256, id.run.PlanSHA256, id.run.SettingsSHA256, id.run.ProfileSHA256,
		id.run.PriceTableSHA256, id.run.PriceKey, id.run.Stage)
	if o.FinancialProtocol == artifact.FinancialProtocol {
		h, _ = artifact.HashArray("e1-answer-run-local-budget/1", o.FinancialProtocol, h)
	}
	id.run.RunID = h[:32]
	return id, id.run.validate()
}
