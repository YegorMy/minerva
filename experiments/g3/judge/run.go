package judge

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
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
	// SyntheticRound names the synthetic round of judge synthetic ("" = the legacy round). It
	// belongs to the synthetic path only.
	SyntheticRound string
}

func (o RunOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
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

// stage is the resolved budget of one judge scope: legacy (subscription, no dollars, the G3
// ledger of the caller) or funded (metered, a hard reserve per call, the Anthropic ledger).
type stage struct {
	scope, name string
	callsCap    int
	funded      bool
	funding     rundb.Funding // funded only
	resolved    rundb.ResolvedFunding
	capPico     int64
	reserve     int64
	tbl         *pricetable.Table
	prof        runner.Profile
}

// productionRequest is the largest request the judge may send for the profile.
func productionRequest(prof runner.Profile) runner.Request {
	return runner.Request{TaskID: "production-limits", AttemptID: "production-limits", Instructions: instructions, Input: "x", Schema: SchemaBytes(),
		Limits: runner.Limits{MaxInputBytes: MaxInputBytes, MaxOutputBytes: MaxOutputBytes, MaxOutputTokens: prof.MaxOutputTokens}}
}

// BindPricing checks that the price table prices the effective runner profile (a hard reserve for
// the production limits) and returns the binding a plan stores beside the judge identity. The
// profile is the one the backend reports (the semantic profile), not the settings bytes.
func BindPricing(prof runner.Profile, priceTable []byte) (JudgePricingBinding, error) {
	tbl, err := pricetable.Parse(priceTable)
	if err != nil {
		return JudgePricingBinding{}, ident.Fail(ident.CodeLedgerSchema, "judge price table")
	}
	if prof.Kind != "anthropic" {
		return JudgePricingBinding{}, ident.Fail(ident.CodeUsage, "pricing binds an anthropic judge profile only")
	}
	if r, err := tbl.AnthropicReserve(prof, productionRequest(prof)); err != nil || r <= 0 {
		return JudgePricingBinding{}, ident.Fail(ident.CodeBudget, "the price table has no tiered Anthropic reserve for the judge profile")
	}
	return JudgePricingBinding{SemanticProfileDigest: model.RunnerProfileDigest(prof), PriceTableID: tbl.PriceTableID()}, nil
}

// scopeNames maps a plan scope to its allocation stage and default (and maximum) calls cap.
func scopeNames(plan JudgePlan) (stageName string, maxCalls int, err error) {
	if plan.BudgetScope != EvalScope && plan.Scheduled != 0 { // an eval-only field in another scope
		return "", 0, drift("judge plan")
	}
	switch plan.BudgetScope {
	case EvalScope:
		// the cap is sealed from the SCHEDULED tasks of the frozen answer plan, never from the accepted ones
		n := plan.Scheduled
		if n < 1 || n > math.MaxInt/MaxAttempts || n < len(plan.Links) {
			return "", 0, drift("judge plan")
		}
		return Stage, MaxAttempts * n, nil
	case BudgetScope:
		return Stage, CallsCap, nil
	case ReferenceScope:
		return ReferenceStage, ReferenceCallsCap, nil
	}
	if rd, ok := syntheticRoundByScope(plan.BudgetScope); ok {
		return SyntheticStage, rd.callsCap, nil
	}
	return "", 0, drift("judge plan")
}

func (o RunOptions) callsCapFor(maxCalls int) (int, error) {
	if o.CallsCap < 0 || o.CallsCap > maxCalls {
		return 0, ident.Fail(ident.CodeUsage, "calls cap")
	}
	if o.CallsCap == 0 {
		return maxCalls, nil
	}
	return o.CallsCap, nil
}

// resolveStage validates the funding of a plan before anything is written or sent. A plan with a
// pricing binding is an API judge: metered, Anthropic-funded, every call reserved. A plan
// without one is the subscription judge and takes no funding options.
func resolveStage(plan JudgePlan, b runner.Backend, o RunOptions) (stage, error) {
	name, maxCalls, err := scopeNames(plan)
	if err != nil {
		return stage{}, err
	}
	callsCap, err := o.callsCapFor(maxCalls)
	if err != nil {
		return stage{}, err
	}
	st := stage{scope: plan.BudgetScope, name: name, callsCap: callsCap}
	// backend kind, pricing and funding agree or nothing runs: an Anthropic backend is always the
	// priced, funded path, and a priced plan always needs an Anthropic backend
	isAPI := b.Profile().Kind == "anthropic"
	if isAPI != (plan.Pricing != nil) {
		return stage{}, ident.Fail(ident.CodeBudget, "an anthropic judge backend needs the priced, funded plan, and a priced plan an anthropic backend")
	}
	if plan.Pricing == nil {
		if o.Funding != (rundb.Funding{}) || o.StageCapPico != 0 || len(o.PriceTable) != 0 {
			return stage{}, ident.Fail(ident.CodeUsage, "funding options need a priced (API) judge plan")
		}
		if o.LedgerPath == "" {
			return stage{}, ident.Fail(ident.CodeBudget, "a judge run needs the aggregate ledger for its allocation")
		}
		return st, nil
	}
	if o.Funding.Source != rundb.FundingAnthropic {
		return stage{}, ident.Fail(ident.CodeBudget, "an API judge is funded from the anthropic ledger")
	}
	if o.LedgerPath != "" || o.TotalCapPico != 0 {
		return stage{}, ident.Fail(ident.CodeUsage, "one ledger only: the legacy ledger options cannot be combined with the anthropic funding")
	}
	rf, err := o.Funding.Resolve()
	if err != nil {
		return stage{}, ident.Fail(ident.CodeUsage, "anthropic funding")
	}
	if o.StageCapPico <= 0 || o.StageCapPico > rf.TotalCapPico {
		return stage{}, ident.Fail(ident.CodeBudget, "the stage cap must be positive and within the credit")
	}
	if len(o.PriceTable) == 0 {
		return stage{}, ident.Fail(ident.CodeBudget, "an API judge needs its price table")
	}
	tbl, err := pricetable.Parse(o.PriceTable)
	if err != nil {
		return stage{}, ident.Fail(ident.CodeLedgerSchema, "judge price table")
	}
	prof := b.Profile()
	if tbl.PriceTableID() != plan.Pricing.PriceTableID {
		return stage{}, drift("price table")
	}
	if model.RunnerProfileDigest(prof) != plan.Pricing.SemanticProfileDigest {
		return stage{}, drift("judge backend profile")
	}
	reserve, err := tbl.AnthropicReserve(prof, productionRequest(prof))
	if err != nil || reserve <= 0 {
		return stage{}, ident.Fail(ident.CodeBudget, "the price table has no tiered Anthropic reserve for the judge profile")
	}
	if o.StageCapPico < reserve {
		return stage{}, ident.Fail(ident.CodeBudget, "the stage cap is below the reserve of one call")
	}
	st.funded, st.funding, st.resolved, st.capPico, st.reserve, st.tbl, st.prof = true, o.Funding, rf, o.StageCapPico, reserve, tbl, prof
	return st, nil
}

func (st stage) allocation(parent ident.SHA256, root, instance string) rundb.Allocation {
	a := rundb.Allocation{Scope: st.scope, Stage: st.name, CapPico: st.capPico, CallsCap: st.callsCap,
		Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "judge-" + string(parent)[:16], InstanceID: instance, ParentPlanID: parent}}
	if st.funded {
		a.Funding = st.funding
	}
	return a
}

func (st stage) spec(plan JudgePlan) rundb.RunSpec {
	parent := plan.AnswerPlanID
	alloc := st.allocation(parent, "", "")
	x := map[string]any{"timeout_s": int(CallTimeout / time.Second), "concurrency": Concurrency, "retry_policy": ident.HashBytes([]byte(retryPolicy))}
	billing := rundb.BillingSubscription
	if st.funded {
		billing = rundb.BillingMetered
		x["price_table"], x["semantic_profile"], x["reserve_pico"] = plan.Pricing.PriceTableID, plan.Pricing.SemanticProfileDigest, st.reserve
	}
	extra, _ := json.Marshal(x)
	spec := rundb.RunSpec{Scope: st.scope, Kind: "judge", PlanSHA: parent, AllocationID: alloc.ID(), StageCapPico: st.capPico, CallsCap: st.callsCap,
		Billing: billing, MaxAttempts: MaxAttempts, Retry: append([]string(nil), retryCodes...), Extra: string(extra)}
	if st.funded {
		spec.Funding = st.funding
	}
	return spec
}

// ledger is the one aggregate ledger of the stage and its total.
func (st stage) ledger(o RunOptions) rundb.Funding {
	if st.funded {
		return st.funding
	}
	total := o.TotalCapPico
	if total == 0 {
		total = defaultTotalCap
	}
	return rundb.Funding{LedgerPath: o.LedgerPath, TotalCapPico: total}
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
	if (plan.BudgetScope != BudgetScope && plan.BudgetScope != ReferenceScope && plan.BudgetScope != EvalScope) || plan.JudgePlanID == "" || planID(plan) != plan.JudgePlanID {
		return nil, drift("judge plan")
	}
	if ident.HashBytes(o.ProfileBytes) != plan.Judge.RunnerProfileSHA {
		return nil, drift("judge runner profile bytes")
	}
	// the identity must be that of the prompt, template, schema, parser, retry policy and rubric
	// this code actually executes; an older identity is refused, not run with today's code
	if plan.Judge != DefaultIdentity(o.ProfileBytes) {
		return nil, drift("judge identity differs from the implementation")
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
	if o.SyntheticRound != "" {
		return ident.Fail(ident.CodeUsage, "a synthetic round belongs to judge synthetic only")
	}
	st, err := resolveStage(plan, b, o)
	if err != nil {
		return err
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
	row, err := d.EnsureRun(st.spec(plan))
	if err != nil {
		return err
	}
	// the run lease serializes the version count, the check and the marker insert: a losing
	// registration writes nothing
	owner := o.Owner
	if owner == "" {
		owner = "g3-judge"
	}
	if err := d.Lease(st.scope, owner, 2*CallTimeout+time.Minute, o.now()); err != nil {
		return err
	}
	defer d.Unlease(st.scope, owner)
	existing, err := d.Tasks(st.scope)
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
	specs := []rundb.TaskSpec{{TaskID: marker, Kind: versionKind, Scope: st.scope, QID: "-", RequestSHA: jid, State: rundb.StateUnrun}}
	for _, w := range ws {
		specs = append(specs, rundb.TaskSpec{TaskID: w.key, Kind: "judge", Scope: st.scope, Cell: w.link.Cell, QID: qidOf(w.link.TaskID),
			RequestSHA: ident.SHA256(w.fp), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(specs); err != nil {
		return err
	}
	a := st.allocation(plan.AnswerPlanID, root, row.InstanceID)
	a.Funding = st.ledger(o)
	if err := d.BindAllocation(a); err != nil { // the scope records its own allocation terms before the ledger line exists
		return err
	}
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
	if o.SyntheticRound != "" {
		return RunReport{}, ident.Fail(ident.CodeUsage, "a synthetic round belongs to judge synthetic only")
	}
	st, err := resolveStage(plan, b, o)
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
	row, err := d.Run(st.scope)
	if err != nil {
		return RunReport{}, ident.Fail(ident.CodeUsage, "the judge plan is not registered")
	}
	if _, err := d.EnsureRun(st.spec(plan)); err != nil {
		return RunReport{}, err
	}
	root, err := canonRoot(runDir)
	if err != nil {
		return RunReport{}, err
	}
	if err := rundb.VerifyAllocation(st.ledger(o).LedgerPath, st.allocation(plan.AnswerPlanID, root, row.InstanceID)); err != nil {
		return RunReport{}, err
	}
	owner := o.Owner
	if owner == "" {
		owner = "g3-judge"
	}
	if err := d.Lease(st.scope, owner, 2*CallTimeout+time.Minute, o.now()); err != nil {
		return RunReport{}, err
	}
	defer d.Unlease(st.scope, owner)
	if _, err := d.RecoverRunning(o.now()); err != nil {
		return RunReport{}, err
	}
	rows, err := d.Tasks(st.scope)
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
	ex := &executor{d: d, cap: &capture{Backend: b}, o: o, st: st}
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
	st   stage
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
		adm, err := e.d.Admit(rundb.AdmitIn{TaskID: w.key, RunnerFP: w.fp, ReservePico: e.st.reserve, Now: e.o.now()})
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
	in := rundb.FinishIn{AttemptID: adm.AttemptID, ClaimSeq: adm.ClaimSeq, Usage: res.Usage, Now: e.o.now()}
	// cost books the money of an attempt that may have reached the provider: the subscription
	// judge has none; a metered attempt is priced by the table from its typed billing basis
	// (chargeable: the tariff, free_proven: zero, uncertain or unpriceable: unknown, the
	// reserve stays held).
	cost := func() {
		if e.st.funded {
			in.CostPico, in.CostKnown = e.st.tbl.Cost(e.st.prof, res.Usage)
		} else {
			in.CostKnown = true
		}
	}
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
		in.Status, in.ErrorCode, in.CostKnown = string(rundb.StateFailed), string(res.ErrorCode), true // rejected before dispatch
		if in.ErrorCode == "" {
			in.ErrorCode = string(runner.CodeInvalidRequest)
		}
	case res.Status == runner.StatusOK:
		cost()
		accept(res.Payload)
	case res.Status == runner.StatusFailed:
		cost()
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
			in.Status, in.ErrorCode, in.CostKnown = rundb.StatusCancelled, string(runner.CodeCancelled), true // never dispatched
		} else {
			cost()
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
	rows, err := d.Tasks(plan.BudgetScope)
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
	if r.Calls, err = d.Calls(plan.BudgetScope); err != nil {
		return r, err
	}
	run, err := d.Run(plan.BudgetScope)
	r.CallsCap, r.AllocationState = run.CallsCap, run.AllocationState
	if err == nil && run.Funding.Source == rundb.FundingAnthropic {
		ex, xerr := d.Exposure(plan.BudgetScope)
		r.Funding, r.Exposure, err = rundb.FundingAnthropic, &ex, xerr
	}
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
	rows, err := d.Tasks(plan.BudgetScope)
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

// Validate runs every local funding and pricing check of Register and Run (stage cap, price
// table, binding, reserve) for a plan and the backend that will run it, without opening a
// database, writing a ledger or sending anything. The CLI calls it before the key is looked up.
func Validate(plan JudgePlan, b runner.Backend, o RunOptions) error {
	if o.SyntheticRound != "" {
		return ident.Fail(ident.CodeUsage, "a synthetic round belongs to judge synthetic only")
	}
	_, err := resolveStage(plan, b, o)
	return err
}

// PlanCallsCap reads the calls cap of the judge scope of a plan; read-only. ScopeCallsCap stays the
// lookup of the cal scope.
func PlanCallsCap(runDir string, plan JudgePlan) (int, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return 0, err
	}
	defer d.Close()
	r, err := d.Run(plan.BudgetScope)
	return r.CallsCap, err
}
