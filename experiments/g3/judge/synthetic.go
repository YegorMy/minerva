package judge

import (
	"context"
	"encoding/json"
	"os"
	"sync"

	"aluna/minerva/experiments/evalkit/attempt"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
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
	// SyntheticCallsCap bounds every attempt of every judge version in the scope (the original and
	// one amendment, whatever their case sets): per-call admission refuses the 61st.
	SyntheticCallsCap = 60
)

// syntheticRound is one named synthetic round: its scope, its calls cap and how many judge ids it
// may hold. Exactly two exist: the legacy round ("") and temporal-v3. Both use the legacy anchor
// parent and the stage judge-synthetic; the scope tells their allocations apart.
type syntheticRound struct {
	name, scope string
	callsCap    int
	maxVersions int
}

const syntheticScopeR2 = "g3-cal-judge-synth-r2"

var syntheticRounds = []syntheticRound{
	{"", SyntheticScope, SyntheticCallsCap, MaxVersions},
	{"temporal-v3", syntheticScopeR2, 48, 1},
}

func roundOf(name string) (syntheticRound, error) {
	for _, r := range syntheticRounds {
		if r.name == name {
			return r, nil
		}
	}
	return syntheticRound{}, ident.Fail(ident.CodeUsage, "synthetic round")
}

func syntheticRoundByScope(scope string) (syntheticRound, bool) {
	for _, r := range syntheticRounds {
		if r.scope == scope {
			return r, true
		}
	}
	return syntheticRound{}, false
}

const (
	syntheticKind = "judge-synth"
	// bindingKind marks the immutable JudgeID -> CasesSHA row of a version; it is not work.
	bindingKind = "judge-synth-cases"
	// legacySyntheticCasesSHA is the CasesSHA of the v1 case set. The scope's parent, and with it
	// the RunSpec and the allocation of the first synthetic run, was derived from it; it stays
	// the family anchor for every later case set, so nothing is migrated.
	legacySyntheticCasesSHA = "e6d1318baef57007a0f61b5de2aa3799b56fefb02b4f0ea3e4133be52bcd216d"
)

// SyntheticCasesSHA identifies the pre-written case set.
func SyntheticCasesSHA() ident.SHA256 { return ident.HashBytes(syntheticBytes) }

// syntheticParent is the fixed parent of the scope: every judge version and every case set
// shares it. It is anchored on the legacy v1 case set, not on the active one.
func syntheticParent() ident.SHA256 {
	h, _ := ident.HashArray("g3-judge-synth/1", legacySyntheticCasesSHA)
	return h
}

// checkCaseBinding compares the case set this binary would run for jid with the one the scope
// recorded for that judge. A version marker without a binding row is a legacy (v1) version,
// bound to the legacy case set; a binding without its marker, or any other inconsistency, is
// refused. It returns whether the binding row has to be written with the marker.
func checkCaseBinding(existing []rundb.TaskRow, jid ident.SHA256, scope string) (writeBinding bool, err error) {
	marker, bound := "judge-version/"+string(jid), "judge-cases/"+string(jid)
	var m, b *rundb.TaskRow
	for i := range existing {
		switch existing[i].TaskID {
		case marker:
			m = &existing[i]
		case bound:
			b = &existing[i]
		}
	}
	const differs = "synthetic case set differs from the one recorded for this judge"
	switch {
	case m == nil && b == nil:
		return true, nil
	case m == nil:
		return false, ident.Fail(ident.CodeIdentityDrift, "synthetic case binding without its judge version")
	case m.Kind != versionKind || m.RequestSHA != jid:
		return false, ident.Fail(ident.CodeIdentityDrift, "synthetic judge version row")
	case b == nil: // a legacy version: it ran the v1 case set
		if SyntheticCasesSHA() != ident.SHA256(legacySyntheticCasesSHA) {
			return false, ident.Fail(ident.CodeIdentityDrift, differs)
		}
		return false, nil
	case b.Kind != bindingKind || b.Scope != scope || b.QID != "-" || b.State != rundb.StateUnrun:
		return false, ident.Fail(ident.CodeIdentityDrift, "synthetic case binding row")
	case b.RequestSHA != SyntheticCasesSHA():
		return false, ident.Fail(ident.CodeIdentityDrift, differs)
	}
	return true, nil
}

// remainingAttempts is how many more attempts the active case set may still be admitted for,
// by the same rules Admit applies: an unrun or budget-blocked case has what is left of
// MaxAttempts, a failed or unparsed case only while its last error is on the retry list, and a
// finished, exhausted, unknown or running case none.
func remainingAttempts(d *rundb.DB, ws []work, existing []rundb.TaskRow) (int, error) {
	byID := map[string]rundb.TaskRow{}
	for _, t := range existing {
		byID[t.TaskID] = t
	}
	total := 0
	for _, w := range ws {
		t, ok := byID[w.key]
		if !ok {
			total += MaxAttempts
			continue
		}
		atts, err := d.Attempts(w.key)
		if err != nil {
			return 0, err
		}
		dispatched, lastCode := 0, ""
		for _, a := range atts {
			if a.Status != rundb.StatusCancelled {
				dispatched++
			}
			lastCode = a.ErrorCode
		}
		left := MaxAttempts - dispatched
		if left < 0 {
			left = 0
		}
		switch t.State {
		case rundb.StateUnrun, rundb.StateBudgetBlocked:
			total += left
		case rundb.StateFailed, rundb.StateProtocolError:
			if retryable(lastCode) {
				total += left
			}
		}
	}
	return total, nil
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
	rd, plan, st, cases, err := syntheticStage(b, o)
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
	row, err := d.EnsureStandaloneRun(st.spec(plan))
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
	if err := d.Lease(rd.scope, owner, 2*CallTimeout+60e9, o.now()); err != nil {
		return SyntheticResult{}, err
	}
	defer d.Unlease(rd.scope, owner)
	// at most the original judge and one amendment, like the judge scope; a third id is refused
	// before the allocation, any task or any request
	existing, err := d.Tasks(rd.scope)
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
	if !known && versions >= rd.maxVersions {
		return SyntheticResult{}, ident.Fail(ident.CodeUsage, "judge amendment limit reached")
	}
	// the case set must be the one this judge id was recorded with, and what is still admissible
	// must fit the scope cap next to every attempt already recorded; both before the allocation
	writeBinding, err := checkCaseBinding(existing, jid, rd.scope)
	if err != nil {
		return SyntheticResult{}, err
	}
	recorded, err := d.Calls(rd.scope)
	if err != nil {
		return SyntheticResult{}, err
	}
	remaining, err := remainingAttempts(d, ws, existing)
	if err != nil {
		return SyntheticResult{}, err
	}
	if recorded+remaining > rd.callsCap {
		return SyntheticResult{}, ident.Fail(ident.CodeBudget, "the synthetic calls cap cannot cover the remaining attempts of this case set")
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
	specs := []rundb.TaskSpec{{TaskID: marker, Kind: versionKind, Scope: rd.scope, QID: "-", RequestSHA: jid, State: rundb.StateUnrun}}
	if writeBinding { // a legacy version never gets a binding afterwards
		specs = append(specs, rundb.TaskSpec{TaskID: "judge-cases/" + string(jid), Kind: bindingKind, Scope: rd.scope, QID: "-", RequestSHA: SyntheticCasesSHA(), State: rundb.StateUnrun})
	}
	for i, w := range ws {
		specs = append(specs, rundb.TaskSpec{TaskID: w.key, Kind: syntheticKind, Scope: rd.scope, Cell: "synthetic", QID: cases[i].Name,
			RequestSHA: ident.SHA256(w.fp), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(specs); err != nil {
		return SyntheticResult{}, err
	}
	if _, err := d.RecoverRunning(o.now()); err != nil {
		return SyntheticResult{}, err
	}
	rows, err := d.Tasks(rd.scope)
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
	ex := &executor{d: d, cap: &attempt.CaptureBackend{Backend: b, MaxOutputBytes: MaxOutputBytes}, o: o, st: st}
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
	rows, err = d.Tasks(rd.scope)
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
func syntheticStage(b runner.Backend, o RunOptions) (syntheticRound, JudgePlan, stage, []SyntheticCase, error) {
	rd, err := roundOf(o.SyntheticRound)
	if err != nil {
		return rd, JudgePlan{}, stage{}, nil, err
	}
	if !isAnthropicSettings(o.ProfileBytes) {
		return rd, JudgePlan{}, stage{}, nil, ident.Fail(ident.CodeUsage, "synthetic cases on a metered judge need an anthropic profile")
	}
	cases, err := SyntheticCases()
	if err != nil {
		return rd, JudgePlan{}, stage{}, nil, err
	}
	if MaxAttempts*len(cases) > rd.callsCap {
		return rd, JudgePlan{}, stage{}, nil, ident.Fail(ident.CodeBudget, "the synthetic calls cap is below the case set")
	}
	binding, err := BindPricing(b.Profile(), o.PriceTable)
	if err != nil {
		return rd, JudgePlan{}, stage{}, nil, err
	}
	plan := JudgePlan{AnswerPlanID: syntheticParent(), Judge: DefaultIdentity(o.ProfileBytes), Pricing: &binding, BudgetScope: rd.scope}
	st, err := resolveStage(plan, b, o)
	return rd, plan, st, cases, err
}

// ValidateSynthetic is the local half of RunSyntheticMetered, for the CLI to call before the key
// is looked up.
func ValidateSynthetic(b runner.Backend, o RunOptions) error {
	_, _, _, _, err := syntheticStage(b, o)
	return err
}

// SyntheticStatus reads the budget state of a standalone synthetic run directory: the one known
// synthetic scope it holds. Two scopes, a foreign or unknown scope, an empty run.db or an
// unreadable scope list is an error, never a status of some other scope; read-only.
func SyntheticStatus(runDir string) (RunReport, error) {
	d, err := rundb.OpenReadOnly(runDir)
	if err != nil {
		return RunReport{}, err
	}
	defer d.Close()
	scopes, err := d.Scopes()
	if err != nil {
		return RunReport{}, err
	}
	if len(scopes) != 1 {
		return RunReport{}, ident.Fail(ident.CodeScopeMismatch, "the run.db does not hold exactly one synthetic scope")
	}
	scope := scopes[0]
	if _, ok := syntheticRoundByScope(scope); !ok {
		return RunReport{}, ident.Fail(ident.CodeScopeMismatch, "the run.db scope is not a synthetic scope")
	}
	var r RunReport
	run, err := d.Run(scope)
	if err != nil {
		return r, err
	}
	if r.Calls, err = d.Calls(scope); err != nil {
		return r, err
	}
	r.CallsCap, r.AllocationState = run.CallsCap, run.AllocationState
	if run.Funding.Source == rundb.FundingAnthropic {
		ex, xerr := d.Exposure(scope)
		r.Funding, r.Exposure, err = rundb.FundingAnthropic, &ex, xerr
	}
	return r, err
}
