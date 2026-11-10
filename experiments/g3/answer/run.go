package answer

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// ErrSimulatedCrash is returned when a Fault fires.
var ErrSimulatedCrash = errors.New("answer: simulated crash")

// work is one dispatchable task, fully verified before any call is made.
type work struct {
	task PlanTask
	req  runner.Request
	pc   retrieve.PackedContext
}

func (o RunOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o RunOptions) sleep(d time.Duration) {
	if o.Sleep != nil {
		o.Sleep(d)
		return
	}
	time.Sleep(d)
}

func dispatchable(s rundb.State) bool {
	switch s {
	case StateUnrun, StateBudgetBlocked, StateFailed, StateProtocolError:
		return true
	}
	return false
}

// verify re-derives every identity of the plan from the run options and the backend and
// refuses on any difference, before a single call.
func verify(plan AnswerPlan, b runner.Backend, o RunOptions) (*pricetable.Table, error) {
	drift := func(w string) error { return ident.Fail(ident.CodeIdentityDrift, w) }
	switch {
	case plan.Suite != o.Suite:
		return nil, drift("suite pin")
	case plan.InstructionsSHA != InstructionsSHA() || plan.SchemaSHA != SchemaSHA() || plan.RendererVersionSHA != RendererVersionSHA():
		return nil, drift("answer text")
	case plan.ProfileSHA != ident.HashBytes(o.ProfileBytes):
		return nil, drift("profile")
	case plan.AnswerReserveSHA != ident.HashBytes(o.Reserve):
		return nil, drift("answer reserve")
	case plan.CodeSHA != o.CodeSHA:
		return nil, drift("code")
	}
	prof := b.Profile()
	if prof.MaxOutputTokens != MaxOutputTokens {
		return nil, drift("backend profile")
	}
	if plan.Budget.Billing != rundb.BillingMetered {
		return nil, nil
	}
	tbl, err := parseReserve(o.Reserve)
	if err != nil {
		return nil, err
	}
	reserve, err := ReserveFor(o.Reserve, prof)
	if err != nil {
		return nil, drift("answer reserve for the backend profile")
	}
	for _, t := range plan.Tasks {
		if t.State == StateUnrun && t.ReservePico != reserve {
			return nil, drift("reserve")
		}
	}
	return tbl, nil
}

// Run dispatches every dispatchable planned task through admission; resume is the same call.
// Accepted answers are final and replay without the runner; a running attempt left by a crash
// becomes unknown and keeps its reserve; nothing is dispatched twice.
func Run(ctx context.Context, runDir string, b runner.Backend, o RunOptions) (RunReport, error) {
	plan, err := LoadPlan(runDir)
	if err != nil {
		return RunReport{}, err
	}
	tbl, err := verify(plan, b, o)
	if err != nil {
		return RunReport{}, err
	}
	prof := b.Profile()
	qs := map[string]string{}
	for _, q := range o.Questions {
		qs[string(q.ID)] = q.Query
	}
	d, err := rundb.Open(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	row, err := d.Run(plan.scope())
	if err != nil || row.PlanSHA != plan.PlanID || row.Extra != planExtra(plan) {
		return RunReport{}, ident.Fail(ident.CodeIdentityDrift, "run.db")
	}
	if _, err := d.EnsureRun(plan.runSpec()); err != nil {
		return RunReport{}, err
	}
	if plan.Budget.Billing == rundb.BillingMetered {
		root, err := filepath.Abs(runDir)
		if err == nil {
			root, err = filepath.EvalSymlinks(root)
		}
		if err != nil {
			return RunReport{}, ident.Fail(ident.CodeUnreadable, "run directory")
		}
		if err := rundb.VerifyAllocation(o.LedgerPath, plan.allocation(root, row.InstanceID)); err != nil {
			return RunReport{}, err
		}
	}
	owner := o.Owner
	if owner == "" {
		owner = "g3-answer"
	}
	if err := d.Lease(plan.scope(), owner, 2*plan.Attempts.Timeout+time.Minute, o.now()); err != nil {
		return RunReport{}, err
	}
	defer d.Unlease(plan.scope(), owner)
	if _, err := d.RecoverRunning(o.now()); err != nil {
		return RunReport{}, err
	}
	rows, err := d.Tasks(plan.scope())
	if err != nil {
		return RunReport{}, err
	}
	state := map[string]rundb.State{}
	for _, r := range rows {
		state[r.TaskID] = r.State
	}
	var todo []work
	for _, t := range plan.Tasks {
		if t.State != StateUnrun || !dispatchable(state[t.TaskID]) {
			continue
		}
		pc, rec, err := retrieve.LoadRecord(runDir, t.TaskID)
		q, ok := qs[string(t.Question)]
		if err != nil || !ok || rec.PayloadSHA != t.PayloadSHA || rec.QuerySHA != hashQuery(q) || rec.StoreID != t.StoreID {
			return RunReport{}, ident.Fail(ident.CodeIdentityDrift, "retrieval "+t.TaskID)
		}
		input, err := RenderInput(q, pc.Payload)
		if err != nil {
			return RunReport{}, ident.Fail(ident.CodeIdentityDrift, "input "+t.TaskID)
		}
		req := requestFor(t.TaskID, input)
		fp, err := runner.Fingerprint(req, prof)
		if err != nil || fp != t.RunnerFP || ident.SHA256(fp) != t.RequestSHA {
			return RunReport{}, ident.Fail(ident.CodeIdentityDrift, "request "+t.TaskID)
		}
		todo = append(todo, work{t, req, pc})
	}

	conc := plan.Attempts.Concurrency
	if o.Concurrency > 0 && o.Concurrency < conc {
		conc = o.Concurrency
	}
	ex := &executor{d: d, plan: plan, b: b, o: o, tbl: tbl, prof: prof}
	ch := make(chan work)
	var wg sync.WaitGroup
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := range ch {
				ex.task(ctx, w)
			}
		}()
	}
feed:
	for _, w := range todo {
		select {
		case <-ctx.Done():
			break feed
		case ch <- w:
		}
		if ex.stopped() {
			break
		}
	}
	close(ch)
	wg.Wait()
	rep, rerr := report(d, plan)
	switch {
	case ex.err() != nil:
		return rep, ex.err()
	case rerr != nil:
		return rep, rerr
	}
	return rep, ctx.Err()
}

type executor struct {
	d    *rundb.DB
	plan AnswerPlan
	b    runner.Backend
	o    RunOptions
	tbl  *pricetable.Table
	prof runner.Profile

	mu   sync.Mutex
	fail error
}

func (e *executor) setErr(err error) {
	e.mu.Lock()
	if e.fail == nil {
		e.fail = err
	}
	e.mu.Unlock()
}
func (e *executor) err() error    { e.mu.Lock(); defer e.mu.Unlock(); return e.fail }
func (e *executor) stopped() bool { return e.err() != nil }

func (e *executor) backoff(n int) time.Duration {
	bo := e.plan.Attempts.Backoff
	if len(bo) == 0 || n < 1 {
		return 0
	}
	if n > len(bo) {
		n = len(bo)
	}
	return bo[n-1]
}

func retryable(p AttemptPolicy, code string) bool {
	for _, c := range p.Retry {
		if string(c) == code {
			return true
		}
	}
	return false
}

// task runs one task through admission until it is final, not dispatchable or stopped.
func (e *executor) task(ctx context.Context, w work) {
	for {
		if ctx.Err() != nil || e.stopped() {
			return
		}
		adm, err := e.d.Admit(rundb.AdmitIn{TaskID: w.task.TaskID, RunnerFP: w.task.RunnerFP, ReservePico: w.task.ReservePico, Now: e.o.now()})
		switch {
		case errors.Is(err, rundb.ErrNotDispatchable), ident.CodeOf(err) == ident.CodeBudget:
			return
		case err != nil:
			e.setErr(err)
			return
		}
		if f := e.o.Faults.CrashAfterAdmit; f != nil && f(w.task.TaskID) {
			e.setErr(ErrSimulatedCrash)
			return
		}
		req := w.req
		req.AttemptID = adm.AttemptID
		callCtx, cancel := context.WithTimeout(ctx, e.plan.Attempts.Timeout)
		res, rerr := runner.Run(callCtx, e.b, req)
		cancel()
		in := e.outcome(adm, w, res, rerr)
		if _, err := e.d.Finish(in); err != nil {
			e.setErr(err)
			return
		}
		if f := e.o.Faults.OnFinish; f != nil {
			f(w.task.TaskID)
		}
		if f := e.o.Faults.CrashAfterFinish; f != nil && f(w.task.TaskID) {
			e.setErr(ErrSimulatedCrash)
			return
		}
		if (in.Status == string(StateFailed) || in.Status == string(StateProtocolError)) && adm.N < e.plan.Attempts.MaxAttempts && retryable(e.plan.Attempts, in.ErrorCode) {
			if d := e.backoff(adm.N); d > 0 {
				e.o.sleep(d)
			}
			continue
		}
		return
	}
}

// outcome maps a runner result and the C1 check to the durable outcome of one attempt.
func (e *executor) outcome(adm rundb.Admission, w work, res runner.Result, rerr error) rundb.FinishIn {
	in := rundb.FinishIn{AttemptID: adm.AttemptID, ClaimSeq: adm.ClaimSeq, Usage: res.Usage, Now: e.o.now()}
	cost := func() {
		if e.tbl != nil {
			in.CostPico, in.CostKnown = e.tbl.Cost(e.prof, res.Usage)
		} else {
			in.CostKnown = true
		}
	}
	switch {
	case rerr != nil:
		in.Status, in.ErrorCode, in.CostKnown = string(StateFailed), string(res.ErrorCode), true
		if in.ErrorCode == "" {
			in.ErrorCode = string(runner.CodeInvalidRequest)
		}
	case res.Status == runner.StatusOK:
		cost()
		in.OutputSHA, in.OutputJSON = ident.HashBytes(res.Payload), string(res.Payload)
		out, perr := ParseOutput(res.Payload)
		if perr == nil {
			perr = Validate(out, w.pc)
		}
		if perr != nil {
			in.Status, in.ErrorCode = string(StateProtocolError), string(ProtocolCode)
		} else {
			in.Status = string(StateAccepted)
		}
	case res.Status == runner.StatusFailed:
		cost()
		in.Status, in.ErrorCode = string(StateFailed), string(res.ErrorCode)
	case res.Status == runner.StatusCancelled:
		if res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0 {
			in.Status, in.ErrorCode, in.CostKnown = rundb.StatusCancelled, string(runner.CodeCancelled), true // never dispatched
		} else {
			cost()
			in.Status, in.ErrorCode = string(StateFailed), string(runner.CodeCancelled)
		}
	default:
		in.Status, in.ErrorCode = string(StateUnknown), string(runner.CodeUnknownOutcome)
	}
	return in
}

func report(d *rundb.DB, plan AnswerPlan) (RunReport, error) {
	var r RunReport
	rows, err := d.Tasks(plan.scope())
	if err != nil {
		return r, err
	}
	r.Total = len(rows)
	for _, t := range rows {
		switch t.State {
		case StateAccepted:
			r.Accepted++
		case StateFailed:
			r.Failed++
		case StateProtocolError:
			r.ProtocolError++
		case StateUnknown, StateRunning:
			r.Unknown++
		case StateUnrun:
			r.Unrun++
		case StateRetrievalFailed:
			r.RetrievalFailed++
		case StateBudgetBlocked:
			r.BudgetBlocked++
		}
	}
	if r.Calls, err = d.Calls(plan.scope()); err != nil {
		return r, err
	}
	if r.Exposure, err = d.Exposure(plan.scope()); err != nil {
		return r, err
	}
	run, err := d.Run(plan.scope())
	r.AllocationState = run.AllocationState
	return r, err
}

// Status counts task states from the durable store; read-only.
func Status(runDir string) (RunReport, error) {
	plan, err := LoadPlan(runDir)
	if err != nil {
		return RunReport{}, err
	}
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	return report(d, plan)
}

// Selected reads the accepted answers; read-only, no network, no keys.
func Selected(runDir string) (map[string]SelectedAnswer, error) {
	plan, err := LoadPlan(runDir)
	if err != nil {
		return nil, err
	}
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	rows, err := d.Tasks(plan.scope())
	if err != nil {
		return nil, err
	}
	out := map[string]SelectedAnswer{}
	for _, t := range rows {
		if t.State != StateAccepted {
			continue
		}
		atts, err := d.Attempts(t.TaskID)
		if err != nil {
			return nil, err
		}
		for _, a := range atts {
			if a.ID != t.SelectedAttemptID {
				continue
			}
			o, perr := ParseOutput([]byte(a.OutputJSON))
			if perr != nil || ident.HashBytes([]byte(a.OutputJSON)) != t.SelectedOutputSHA {
				return nil, ident.Fail(ident.CodeHashMismatch, "selected output "+t.TaskID)
			}
			out[t.TaskID] = SelectedAnswer{TaskID: t.TaskID, AttemptID: a.ID, OutputSHA: t.SelectedOutputSHA, AnswerSHA: o.AnswerSHA(), Output: o}
		}
		if _, ok := out[t.TaskID]; !ok {
			return nil, ident.Fail(ident.CodeHashMismatch, "selected attempt "+t.TaskID)
		}
	}
	return out, nil
}
