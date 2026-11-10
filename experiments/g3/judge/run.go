package judge

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/runner"
)

// Call policy (decisions): at most 3 attempts per task, 300 s per call, concurrency 2.
const (
	CallTimeout     = 300 * time.Second
	Concurrency     = 2
	MaxVersions     = 2 // the original judge plus one explicit amendment
	Stage           = "judge"
	UnparsedCode    = "unparsed"
	versionKind     = "judge-version"
	defaultTotalCap = 40_000_000_000_000
)

// retryCodes is the frozen retry whitelist (its text is part of RetryPolicySHA). An unparsed
// verdict (a string outside yes|no) is not on it: the first parsed result is final.
var retryCodes = []string{"transport", "http_status", "malformed_response", "malformed_json", "schema_violation"}

// ErrSimulatedCrash is returned when a Fault fires.
var ErrSimulatedCrash = errors.New("judge: simulated crash")

// OutcomeState is the judge-side state of one task. All eight are distinct.
type OutcomeState string

const (
	StateYes           OutcomeState = "yes"
	StateNo            OutcomeState = "no"
	StateUnparsed      OutcomeState = "unparsed"
	StateFailed        OutcomeState = "failed"
	StateUnknown       OutcomeState = "unknown"
	StateUnrun         OutcomeState = "unrun"
	StateBudgetBlocked OutcomeState = "budget_blocked"
	StateIneligible    OutcomeState = "ineligible"
)

// Outcome is the final judge-side result of one planned task. TaskID is the answer task id.
type Outcome struct {
	TaskID            string
	JudgeTask         string
	JudgeID           ident.SHA256
	AnswerSHA         ident.SHA256
	State             OutcomeState
	Reason            ident.Code
	Explanation       string
	ExplanationDefect string
	Attempts          []answer.Attempt
}

// Faults are test seams that simulate a crash at a point without recording anything further.
type Faults struct {
	CrashAfterAdmit  func(taskKey string) bool
	CrashAfterFinish func(taskKey string) bool
}

// RunOptions drives Register and Run. The judge runner profile is the exact settings bytes;
// no provider is implemented here.
type RunOptions struct {
	ProfileBytes []byte
	LedgerPath   string // aggregate ledger: required, the allocation must be acknowledged before any call
	TotalCapPico int64  // 0 = $40
	Owner        string
	Concurrency  int // 0 = 2; never above 2
	CallsCap     int // 0 = 705; a lower cap is allowed, a higher one never
	// Anthropic-funded (metered) judge: the funding names the one ledger (the legacy LedgerPath
	// and TotalCapPico must then be empty), StageCapPico is the batch --max-usd and PriceTable
	// the price-table/2 bytes behind the plan's pricing binding.
	Funding      rundb.Funding
	StageCapPico int64
	PriceTable   []byte
	Now          func() time.Time
	Sleep        func(time.Duration)
	Faults       Faults
}

func (o RunOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o RunOptions) callsCap() (int, error) {
	if o.CallsCap < 0 || o.CallsCap > CallsCap {
		return 0, ident.Fail(ident.CodeUsage, "calls cap")
	}
	if o.CallsCap == 0 {
		return CallsCap, nil
	}
	return o.CallsCap, nil
}

// RunReport counts the judge tasks of one plan and the shared scope.
type RunReport struct {
	Total           int    `json:"total"`
	Yes             int    `json:"yes"`
	No              int    `json:"no"`
	Unparsed        int    `json:"unparsed"`
	Failed          int    `json:"failed"`
	Unknown         int    `json:"unknown"`
	Unrun           int    `json:"unrun"`
	BudgetBlocked   int    `json:"budget_blocked"`
	Calls           int    `json:"calls"`
	CallsCap        int    `json:"calls_cap"`
	AllocationState string `json:"allocation_state"`
	// Funded (API) judge only; omitted for the legacy subscription judge.
	Funding  string          `json:"funding,omitempty"`
	Exposure *rundb.Exposure `json:"exposure,omitempty"`
}

func scopeSpec(parent ident.SHA256, callsCap int) rundb.RunSpec {
	alloc := rundb.Allocation{Scope: BudgetScope, Stage: Stage, CallsCap: callsCap, Binding: rundb.ExecBinding{ParentPlanID: parent}}
	extra, _ := json.Marshal(map[string]any{"timeout_s": int(CallTimeout / time.Second), "concurrency": Concurrency, "retry_policy": ident.HashBytes([]byte(retryPolicy))})
	return rundb.RunSpec{Scope: BudgetScope, Kind: "judge", PlanSHA: parent, AllocationID: alloc.ID(), StageCapPico: 0, CallsCap: callsCap,
		Billing: rundb.BillingSubscription, MaxAttempts: MaxAttempts, Retry: append([]string(nil), retryCodes...), Extra: string(extra)}
}

func allocationFor(parent ident.SHA256, callsCap int, root, instance string) rundb.Allocation {
	return rundb.Allocation{Scope: BudgetScope, Stage: Stage, CallsCap: callsCap,
		Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "judge-" + string(parent)[:16], InstanceID: instance, ParentPlanID: parent}}
}

// work is one verified dispatchable task.
type work struct {
	key  string
	link PacketLink
	req  runner.Request
	fp   string
}

// verified checks the plan against the packets, the selected answers and the profile bytes
// before anything is written or sent.
func verified(plan JudgePlan, ps []BlindPacket, sel map[string]answer.SelectedAnswer, o RunOptions) ([]work, error) {
	if plan.BudgetScope != BudgetScope || plan.JudgePlanID == "" || planID(plan) != plan.JudgePlanID {
		return nil, drift("judge plan")
	}
	if ident.HashBytes(o.ProfileBytes) != plan.Judge.RunnerProfileSHA {
		return nil, drift("judge runner profile bytes")
	}
	byBlind := map[string]BlindPacket{}
	for _, p := range ps {
		byBlind[p.BlindID] = p
	}
	inPlan := map[string]bool{}
	for _, k := range plan.JudgeTaskIDs {
		inPlan[k] = true
	}
	jid := plan.Judge.ID()
	var ws []work
	seen := map[string]bool{}
	for _, l := range plan.Links {
		key := JudgeTaskKey(plan.AnswerPlanID, l.TaskID, jid, l.AnswerSHA)
		pk, ok := byBlind[l.BlindID]
		s, ok2 := sel[l.TaskID]
		switch {
		case !inPlan[key] || seen[key]:
			return nil, drift("judge task key")
		case !ok || packetSHA(pk) != l.PacketSHA:
			return nil, drift("packet " + l.BlindID)
		case !ok2 || s.AnswerSHA != l.AnswerSHA || s.Output.AnswerSHA() != l.AnswerSHA || l.AnswerPlanID != plan.AnswerPlanID:
			return nil, drift("answer of " + l.TaskID)
		}
		seen[key] = true
		input, err := RenderInput(pk)
		if err != nil {
			return nil, err
		}
		ws = append(ws, work{key: key, link: l, req: requestFor(key, input)})
	}
	if len(seen) != len(plan.JudgeTaskIDs) {
		return nil, drift("judge task set")
	}
	return ws, nil
}

func requestFor(key, input string) runner.Request {
	return runner.Request{TaskID: key, AttemptID: "plan", Instructions: instructions, Input: input, Schema: SchemaBytes(),
		Limits: runner.Limits{MaxInputBytes: MaxInputBytes, MaxOutputBytes: MaxOutputBytes}}
}

func canonRoot(runDir string) (string, error) {
	root, err := filepath.Abs(runDir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return "", ident.Fail(ident.CodeUnreadable, "run directory")
	}
	return root, nil
}

// Register creates (or verifies) the judge scope inside the run.db, registers the tasks of the
// plan, records the judge version (at most MaxVersions per scope) and acknowledges the
// allocation in the aggregate ledger. It sends nothing.
func Register(runDir string, b runner.Backend, plan JudgePlan, ps []BlindPacket, sel map[string]answer.SelectedAnswer, o RunOptions) error {
	callsCap, err := o.callsCap()
	if err != nil {
		return err
	}
	if o.LedgerPath == "" {
		return ident.Fail(ident.CodeBudget, "a judge run needs the aggregate ledger for its allocation")
	}
	ws, err := verified(plan, ps, sel, o)
	if err != nil {
		return err
	}
	for i := range ws {
		if ws[i].fp, err = runner.Fingerprint(ws[i].req, b.Profile()); err != nil {
			return ident.Fail(ident.CodeUsage, "judge request")
		}
	}
	root, err := canonRoot(runDir)
	if err != nil {
		return err
	}
	d, err := rundb.Open(runDir)
	if err != nil {
		return err
	}
	defer d.Close()
	spec := scopeSpec(plan.AnswerPlanID, callsCap)
	row, err := d.EnsureRun(spec)
	if err != nil {
		return err
	}
	existing, err := d.Tasks(BudgetScope)
	if err != nil {
		return err
	}
	jid := plan.Judge.ID()
	marker := "judge-version/" + string(jid)
	versions, known := 0, false
	for _, t := range existing {
		if t.Kind == versionKind {
			versions++
			known = known || t.TaskID == marker
		}
	}
	if !known && versions >= MaxVersions {
		return ident.Fail(ident.CodeUsage, "judge amendment limit reached")
	}
	specs := []rundb.TaskSpec{{TaskID: marker, Kind: versionKind, Scope: BudgetScope, QID: "-", RequestSHA: jid, State: rundb.StateUnrun}}
	for _, w := range ws {
		specs = append(specs, rundb.TaskSpec{TaskID: w.key, Kind: "judge", Scope: BudgetScope, Cell: w.link.Cell, QID: qidOf(w.link.TaskID),
			RequestSHA: ident.SHA256(w.fp), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(specs); err != nil {
		return err
	}
	total := o.TotalCapPico
	if total == 0 {
		total = defaultTotalCap
	}
	a := allocationFor(plan.AnswerPlanID, callsCap, root, row.InstanceID)
	a.Funding = rundb.Funding{LedgerPath: o.LedgerPath, TotalCapPico: total}
	_, err = rundb.SealAllocation(a, o.now())
	return err
}

func qidOf(taskID string) string { return taskID[strings.LastIndex(taskID, "/")+1:] }

// capture remembers the raw completion of an attempt so that a verdict whose only defect is a
// schema-level explanation problem is still found (the runner would report it as a failure).
type capture struct {
	runner.Backend
	m sync.Map
}

func (c *capture) Generate(ctx context.Context, req runner.Request) runner.Completion {
	comp := c.Backend.Generate(ctx, req)
	if comp.Status == runner.StatusOK && len(comp.Content) > 0 && len(comp.Content) <= MaxOutputBytes {
		c.m.Store(req.AttemptID, append([]byte(nil), comp.Content...))
	}
	return comp
}

func (c *capture) take(id string) []byte {
	v, ok := c.m.LoadAndDelete(id)
	if !ok {
		return nil
	}
	return v.([]byte)
}

func dispatchable(s rundb.State) bool {
	switch s {
	case rundb.StateUnrun, rundb.StateBudgetBlocked, rundb.StateFailed, rundb.StateProtocolError:
		return true
	}
	return false
}

// Run dispatches every dispatchable task of the plan through admission; resume is the same
// call. The first parsed verdict is final; an unknown outcome is never re-sent.
func Run(ctx context.Context, runDir string, b runner.Backend, plan JudgePlan, ps []BlindPacket, sel map[string]answer.SelectedAnswer, o RunOptions) (RunReport, error) {
	callsCap, err := o.callsCap()
	if err != nil {
		return RunReport{}, err
	}
	ws, err := verified(plan, ps, sel, o)
	if err != nil {
		return RunReport{}, err
	}
	d, err := rundb.Open(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	row, err := d.Run(BudgetScope)
	if err != nil {
		return RunReport{}, ident.Fail(ident.CodeUsage, "the judge plan is not registered")
	}
	if _, err := d.EnsureRun(scopeSpec(plan.AnswerPlanID, callsCap)); err != nil {
		return RunReport{}, err
	}
	root, err := canonRoot(runDir)
	if err != nil {
		return RunReport{}, err
	}
	if err := rundb.VerifyAllocation(o.LedgerPath, allocationFor(plan.AnswerPlanID, callsCap, root, row.InstanceID)); err != nil {
		return RunReport{}, err
	}
	owner := o.Owner
	if owner == "" {
		owner = "g3-judge"
	}
	if err := d.Lease(BudgetScope, owner, 2*CallTimeout+time.Minute, o.now()); err != nil {
		return RunReport{}, err
	}
	defer d.Unlease(BudgetScope, owner)
	if _, err := d.RecoverRunning(o.now()); err != nil {
		return RunReport{}, err
	}
	rows, err := d.Tasks(BudgetScope)
	if err != nil {
		return RunReport{}, err
	}
	have := map[string]rundb.TaskRow{}
	for _, r := range rows {
		have[r.TaskID] = r
	}
	prof := b.Profile()
	var todo []work
	for _, w := range ws {
		r, ok := have[w.key]
		fp, ferr := runner.Fingerprint(w.req, prof)
		if !ok || ferr != nil || ident.SHA256(fp) != r.RequestSHA {
			return RunReport{}, drift("judge request " + w.link.TaskID)
		}
		w.fp = fp
		if dispatchable(r.State) {
			todo = append(todo, w)
		}
	}
	conc := Concurrency
	if o.Concurrency > 0 && o.Concurrency < conc {
		conc = o.Concurrency
	}
	ex := &executor{d: d, cap: &capture{Backend: b}, o: o}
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
		if ex.err() != nil {
			break
		}
	}
	close(ch)
	wg.Wait()
	rep, rerr := reportOf(d, plan)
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
	cap  *capture
	o    RunOptions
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
func (e *executor) err() error { e.mu.Lock(); defer e.mu.Unlock(); return e.fail }

func backoff(n int) time.Duration { return time.Duration(n) * time.Second }

func retryable(code string) bool {
	for _, c := range retryCodes {
		if c == code {
			return true
		}
	}
	return false
}

func (e *executor) task(ctx context.Context, w work) {
	for {
		if ctx.Err() != nil || e.err() != nil {
			return
		}
		adm, err := e.d.Admit(rundb.AdmitIn{TaskID: w.key, RunnerFP: w.fp, Now: e.o.now()})
		switch {
		case errors.Is(err, rundb.ErrNotDispatchable), ident.CodeOf(err) == ident.CodeBudget:
			return
		case err != nil:
			e.setErr(err)
			return
		}
		if f := e.o.Faults.CrashAfterAdmit; f != nil && f(w.key) {
			e.setErr(ErrSimulatedCrash)
			return
		}
		req := w.req
		req.AttemptID = adm.AttemptID
		callCtx, cancel := context.WithTimeout(ctx, CallTimeout)
		res, rerr := runner.Run(callCtx, e.cap, req)
		cancel()
		in := e.outcome(adm, res, rerr)
		if _, err := e.d.Finish(in); err != nil {
			e.setErr(err)
			return
		}
		if f := e.o.Faults.CrashAfterFinish; f != nil && f(w.key) {
			e.setErr(ErrSimulatedCrash)
			return
		}
		if in.Status == string(rundb.StateFailed) && adm.N < MaxAttempts && retryable(in.ErrorCode) {
			if e.o.Sleep != nil {
				e.o.Sleep(backoff(adm.N))
			} else {
				time.Sleep(backoff(adm.N))
			}
			continue
		}
		return
	}
}

func (e *executor) outcome(adm rundb.Admission, res runner.Result, rerr error) rundb.FinishIn {
	in := rundb.FinishIn{AttemptID: adm.AttemptID, ClaimSeq: adm.ClaimSeq, Usage: res.Usage, CostKnown: true, Now: e.o.now()}
	rawOut := e.cap.take(adm.AttemptID)
	accept := func(b []byte) {
		in.OutputSHA, in.OutputJSON = ident.HashBytes(b), string(b)
		if _, perr := ParseFull(b); perr != nil {
			in.Status, in.ErrorCode = string(rundb.StateProtocolError), UnparsedCode
		} else {
			in.Status = string(rundb.StateAccepted)
		}
	}
	switch {
	case rerr != nil:
		in.Status, in.ErrorCode = string(rundb.StateFailed), string(res.ErrorCode)
		if in.ErrorCode == "" {
			in.ErrorCode = string(runner.CodeInvalidRequest)
		}
	case res.Status == runner.StatusOK:
		accept(res.Payload)
	case res.Status == runner.StatusFailed:
		in.Status, in.ErrorCode = string(rundb.StateFailed), string(res.ErrorCode)
		if (res.ErrorCode == runner.CodeSchemaViolation || res.ErrorCode == runner.CodeMalformedJSON) && len(rawOut) > 0 {
			if _, perr := ParseFull(rawOut); perr == nil {
				in.ErrorCode = ""
				accept(rawOut) // a valid verdict with a defective explanation is final
			} else {
				in.OutputJSON = string(rawOut) // kept: the task ends unparsed, not failed
			}
		}
	case res.Status == runner.StatusCancelled:
		if res.Usage.ProviderRequests != nil && *res.Usage.ProviderRequests == 0 {
			in.Status, in.ErrorCode = rundb.StatusCancelled, string(runner.CodeCancelled)
		} else {
			in.Status, in.ErrorCode = string(rundb.StateFailed), string(runner.CodeCancelled)
		}
	default:
		in.Status, in.ErrorCode = string(rundb.StateUnknown), string(runner.CodeUnknownOutcome)
	}
	return in
}

func stateOf(t rundb.TaskRow, atts []rundb.AttemptRow) (OutcomeState, rundb.AttemptRow) {
	var last rundb.AttemptRow
	if len(atts) > 0 {
		last = atts[len(atts)-1]
	}
	switch t.State {
	case rundb.StateAccepted:
		for _, a := range atts {
			if a.ID == t.SelectedAttemptID {
				p, perr := ParseFull([]byte(a.OutputJSON))
				if perr != nil {
					return StateUnparsed, a
				}
				return OutcomeState(p.Verdict), a
			}
		}
		return StateUnparsed, last
	case rundb.StateProtocolError:
		return StateUnparsed, last
	case rundb.StateFailed:
		if last.OutputJSON != "" {
			return StateUnparsed, last
		}
		return StateFailed, last
	case rundb.StateUnknown, rundb.StateRunning:
		return StateUnknown, last
	case rundb.StateBudgetBlocked:
		return StateBudgetBlocked, last
	}
	return StateUnrun, last
}

func reportOf(d *rundb.DB, plan JudgePlan) (RunReport, error) {
	var r RunReport
	rows, err := d.Tasks(BudgetScope)
	if err != nil {
		return r, err
	}
	have := map[string]rundb.TaskRow{}
	for _, t := range rows {
		have[t.TaskID] = t
	}
	jid := plan.Judge.ID()
	for _, l := range plan.Links {
		r.Total++
		t, ok := have[JudgeTaskKey(plan.AnswerPlanID, l.TaskID, jid, l.AnswerSHA)]
		st := StateUnrun
		if ok {
			atts, err := d.Attempts(t.TaskID)
			if err != nil {
				return r, err
			}
			st, _ = stateOf(t, atts)
		}
		switch st {
		case StateYes:
			r.Yes++
		case StateNo:
			r.No++
		case StateUnparsed:
			r.Unparsed++
		case StateFailed:
			r.Failed++
		case StateUnknown:
			r.Unknown++
		case StateBudgetBlocked:
			r.BudgetBlocked++
		default:
			r.Unrun++
		}
	}
	if r.Calls, err = d.Calls(BudgetScope); err != nil {
		return r, err
	}
	run, err := d.Run(BudgetScope)
	r.CallsCap, r.AllocationState = run.CallsCap, run.AllocationState
	return r, err
}

// Status counts the outcomes of a plan from the durable store; read-only.
func Status(runDir string, plan JudgePlan) (RunReport, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	return reportOf(d, plan)
}

// ScopeCallsCap reads the calls cap of the judge scope; read-only.
func ScopeCallsCap(runDir string) (int, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return 0, err
	}
	defer d.Close()
	r, err := d.Run(BudgetScope)
	return r.CallsCap, err
}

// Outcomes lists one outcome per link of the plan, sorted by task id; a task with no row is
// unrun. Read-only: no network, no keys.
func Outcomes(runDir string, plan JudgePlan) ([]Outcome, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	rows, err := d.Tasks(BudgetScope)
	if err != nil {
		return nil, err
	}
	have := map[string]rundb.TaskRow{}
	for _, t := range rows {
		have[t.TaskID] = t
	}
	jid := plan.Judge.ID()
	var out []Outcome
	for _, l := range plan.Links {
		key := JudgeTaskKey(plan.AnswerPlanID, l.TaskID, jid, l.AnswerSHA)
		o := Outcome{TaskID: l.TaskID, JudgeTask: key, JudgeID: jid, AnswerSHA: l.AnswerSHA, State: StateUnrun}
		if t, ok := have[key]; ok {
			atts, err := d.Attempts(key)
			if err != nil {
				return nil, err
			}
			var sel rundb.AttemptRow
			o.State, sel = stateOf(t, atts)
			if o.State == StateYes || o.State == StateNo {
				if p, perr := ParseFull([]byte(sel.OutputJSON)); perr == nil {
					o.Explanation, o.ExplanationDefect = p.Explanation, p.ExplanationDefect
				}
			}
			if o.State == StateUnparsed || o.State == StateFailed || o.State == StateUnknown {
				o.Reason = ident.Code(sel.ErrorCode)
			}
			for _, a := range atts {
				o.Attempts = append(o.Attempts, answer.Attempt{ID: a.ID, TaskID: a.TaskID, N: a.N, ClaimSeq: a.ClaimSeq, Status: a.Status, ErrorCode: runner.ErrorCode(a.ErrorCode),
					OutputSHA: a.OutputSHA, Usage: a.Usage, Started: a.Started, Finished: a.Finished})
			}
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out, nil
}

// Verify checks that the plan is canonical: its id is the hash of its content.
func (p JudgePlan) Verify() error {
	if p.JudgePlanID == "" || planID(p) != p.JudgePlanID {
		return drift("judge plan")
	}
	return nil
}
