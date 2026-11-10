package judge

import (
	"context"
	"encoding/json"
	"os"
	"sync"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/runner"
)

// The G12 synthetic critical cases on a real (API) judge. They go through the same metered
// admission and funding as the judge stage, in their own scope with their own small calls cap
// and their own allocation in the Anthropic ledger. A refusal of a case is a failure of that case,
// never a verdict; an unknown outcome is never re-sent; the result is bound to the judge id and
// the case set and is written only when every case has a final outcome.
const (
	SyntheticScope = "g3-cal-judge-synth"
	SyntheticStage = "judge-synthetic"
	// SyntheticCallsCap: two judge versions (the original and one amendment) x 10 cases x 3 attempts.
	SyntheticCallsCap = 60
)

const syntheticKind = "judge-synth"

// SyntheticCasesSHA identifies the pre-written case set.
func SyntheticCasesSHA() ident.SHA256 { return ident.HashBytes(syntheticBytes) }

// syntheticParent is the fixed parent of the scope: every judge version shares it.
func syntheticParent() ident.SHA256 {
	h, _ := ident.HashArray("g3-judge-synth/1", string(SyntheticCasesSHA()))
	return h
}

func isAnthropicSettings(settings []byte) bool {
	var p struct {
		Provider string `json:"provider"`
	}
	return json.Unmarshal(settings, &p) == nil && p.Provider == "anthropic"
}

// RunSyntheticMetered sends the synthetic cases of the judge identified by o.ProfileBytes through
// admission and returns the bound result. It is also the resume: finished cases replay without a
// request. It needs o.Funding (anthropic), o.StageCapPico and o.PriceTable like Run, and
// registers nothing outside the synthetic scope of runDir.
func RunSyntheticMetered(ctx context.Context, runDir string, b runner.Backend, o RunOptions) (SyntheticResult, error) {
	plan, st, cases, err := syntheticStage(b, o)
	if err != nil {
		return SyntheticResult{}, err
	}
	id := plan.Judge
	jid := id.ID()
	var ws []work
	for _, c := range cases {
		input, err := RenderInput(c.Packet)
		if err != nil {
			return SyntheticResult{}, err
		}
		key, err := ident.HashArray("g3-judge-synth-task/1", string(jid), c.Name, string(packetSHA(c.Packet)))
		if err != nil {
			return SyntheticResult{}, err
		}
		w := work{key: string(key), req: requestFor(string(key), input)}
		if w.fp, err = runner.Fingerprint(w.req, st.prof); err != nil {
			return SyntheticResult{}, ident.Fail(ident.CodeUsage, "synthetic request")
		}
		ws = append(ws, w)
	}
	root, err := canonRoot(runDir)
	if err != nil {
		if mkerr := os.MkdirAll(runDir, 0o700); mkerr != nil {
			return SyntheticResult{}, ident.Fail(ident.CodeUnreadable, "run directory")
		}
		if root, err = canonRoot(runDir); err != nil {
			return SyntheticResult{}, err
		}
	}
	d, err := rundb.Open(runDir)
	if err != nil {
		return SyntheticResult{}, err
	}
	defer d.Close()
	row, err := d.EnsureRun(st.spec(plan))
	if err != nil {
		return SyntheticResult{}, err
	}
	// The lease serializes everything below: the version count, the check and the marker insert
	// happen under it, so a losing registration (a third version, or a second process) writes
	// nothing. Replay of a known version is unchanged.
	owner := o.Owner
	if owner == "" {
		owner = "g3-judge-synth"
	}
	if err := d.Lease(SyntheticScope, owner, 2*CallTimeout+60e9, o.now()); err != nil {
		return SyntheticResult{}, err
	}
	defer d.Unlease(SyntheticScope, owner)
	// at most the original judge and one amendment, like the judge scope; a third id is refused
	// before the allocation, any task or any request
	existing, err := d.Tasks(SyntheticScope)
	if err != nil {
		return SyntheticResult{}, err
	}
	marker := "judge-version/" + string(jid)
	versions, known := 0, false
	for _, t := range existing {
		if t.Kind == versionKind {
			versions++
			known = known || t.TaskID == marker
		}
	}
	if !known && versions >= MaxVersions {
		return SyntheticResult{}, ident.Fail(ident.CodeUsage, "judge amendment limit reached")
	}
	a := st.allocation(plan.AnswerPlanID, root, row.InstanceID)
	a.Funding = st.ledger(o)
	if err := d.BindAllocation(a); err != nil {
		return SyntheticResult{}, err
	}
	if _, err := rundb.SealAllocation(a, o.now()); err != nil {
		return SyntheticResult{}, err
	}
	if err := rundb.VerifyAllocation(st.ledger(o).LedgerPath, a); err != nil {
		return SyntheticResult{}, err
	}
	specs := []rundb.TaskSpec{{TaskID: marker, Kind: versionKind, Scope: SyntheticScope, QID: "-", RequestSHA: jid, State: rundb.StateUnrun}}
	for i, w := range ws {
		specs = append(specs, rundb.TaskSpec{TaskID: w.key, Kind: syntheticKind, Scope: SyntheticScope, Cell: "synthetic", QID: cases[i].Name,
			RequestSHA: ident.SHA256(w.fp), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(specs); err != nil {
		return SyntheticResult{}, err
	}
	if _, err := d.RecoverRunning(o.now()); err != nil {
		return SyntheticResult{}, err
	}
	rows, err := d.Tasks(SyntheticScope)
	if err != nil {
		return SyntheticResult{}, err
	}
	have := map[string]rundb.TaskRow{}
	for _, r := range rows {
		have[r.TaskID] = r
	}
	var todo []work
	for _, w := range ws {
		if r, ok := have[w.key]; ok && dispatchable(r.State) {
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
	if ex.err() != nil {
		return SyntheticResult{}, ex.err()
	}
	if ctx.Err() != nil {
		return SyntheticResult{}, ctx.Err()
	}
	// every case needs a final outcome; a case still unrun or budget-blocked makes the run incomplete
	rows, err = d.Tasks(SyntheticScope)
	if err != nil {
		return SyntheticResult{}, err
	}
	have = map[string]rundb.TaskRow{}
	for _, r := range rows {
		have[r.TaskID] = r
	}
	res := SyntheticResult{Run: true, Total: len(cases), Failures: []string{}, JudgeID: jid, CasesSHA: SyntheticCasesSHA()}
	for i, w := range ws {
		t := have[w.key]
		atts, err := d.Attempts(w.key)
		if err != nil {
			return SyntheticResult{}, err
		}
		state, _ := stateOf(t, atts)
		switch state {
		case StateUnrun, StateBudgetBlocked:
			return SyntheticResult{}, ident.Fail(ident.CodeBudget, "synthetic run incomplete: "+cases[i].Name+" has no final outcome")
		}
		if string(state) == cases[i].Expected {
			res.Passed++
		} else {
			res.Failures = append(res.Failures, cases[i].Name)
		}
	}
	return res, nil
}

// syntheticStage runs every local check of a synthetic run (profile kind, case set, pricing
// binding, funding, stage cap, reserve) without a database, a ledger or a request.
func syntheticStage(b runner.Backend, o RunOptions) (JudgePlan, stage, []SyntheticCase, error) {
	if !isAnthropicSettings(o.ProfileBytes) {
		return JudgePlan{}, stage{}, nil, ident.Fail(ident.CodeUsage, "synthetic cases on a metered judge need an anthropic profile")
	}
	cases, err := SyntheticCases()
	if err != nil {
		return JudgePlan{}, stage{}, nil, err
	}
	if 2*MaxAttempts*len(cases) > SyntheticCallsCap {
		return JudgePlan{}, stage{}, nil, ident.Fail(ident.CodeBudget, "the synthetic calls cap is below the case set")
	}
	binding, err := BindPricing(b.Profile(), o.PriceTable)
	if err != nil {
		return JudgePlan{}, stage{}, nil, err
	}
	plan := JudgePlan{AnswerPlanID: syntheticParent(), Judge: DefaultIdentity(o.ProfileBytes), Pricing: &binding, BudgetScope: SyntheticScope}
	st, err := resolveStage(plan, b, o)
	return plan, st, cases, err
}

// ValidateSynthetic is the local half of RunSyntheticMetered, for the CLI to call before the key
// is looked up.
func ValidateSynthetic(b runner.Backend, o RunOptions) error {
	_, _, _, err := syntheticStage(b, o)
	return err
}

// SyntheticStatus reads the budget state of the synthetic scope; read-only.
func SyntheticStatus(runDir string) (RunReport, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	var r RunReport
	run, err := d.Run(SyntheticScope)
	if err != nil {
		return r, err
	}
	if r.Calls, err = d.Calls(SyntheticScope); err != nil {
		return r, err
	}
	r.CallsCap, r.AllocationState = run.CallsCap, run.AllocationState
	if run.Funding.Source == rundb.FundingAnthropic {
		ex, xerr := d.Exposure(SyntheticScope)
		r.Funding, r.Exposure, err = rundb.FundingAnthropic, &ex, xerr
	}
	return r, err
}
