package judge

import (
	"context"
	"os"
	"sync"

	"aluna/minerva/experiments/evalkit/attempt"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/runner"
)

// Test-only seams of the judge v2 slice. Nothing here is part of the package API: they let the
// external tests write a scope the way the pre-v2 code wrote it (no case binding, the v1 case
// set), swap the embedded case bytes, and forge attempts, all without a model call.

const legacyAnchorForTest = "e6d1318baef57007a0f61b5de2aa3799b56fefb02b4f0ea3e4133be52bcd216d"

// SetSyntheticBytesForTest replaces the embedded case file bytes until restore is called.
func SetSyntheticBytesForTest(b []byte) (restore func()) {
	old := syntheticBytes
	syntheticBytes = b
	return func() { syntheticBytes = old }
}

// SeedOpts describes what a seeded synthetic scope contains.
type SeedOpts struct {
	Cases      []SyntheticCase
	BindingSHA ident.SHA256 // "" writes no judge-cases binding row (the legacy shape)
	NoMarker   bool         // omit the judge-version marker
	Dispatch   bool         // run the cases through admission after registering
}

func legacyParentForTest() ident.SHA256 {
	h, _ := ident.HashArray("g3-judge-synth/1", legacyAnchorForTest)
	return h
}

func seedStage(b runner.Backend, o RunOptions) (JudgePlan, stage, error) {
	binding, err := BindPricing(b.Profile(), o.PriceTable)
	if err != nil {
		return JudgePlan{}, stage{}, err
	}
	plan := JudgePlan{AnswerPlanID: legacyParentForTest(), Judge: DefaultIdentity(o.ProfileBytes), Pricing: &binding, BudgetScope: SyntheticScope}
	st, err := resolveStage(plan, b, o)
	return plan, st, err
}

func synthKeyForTest(jid ident.SHA256, c SyntheticCase) (string, error) {
	k, err := ident.HashArray("g3-judge-synth-task/1", string(jid), c.Name, string(packetSHA(c.Packet)))
	return string(k), err
}

// SeedSyntheticForTest writes a synthetic scope in the pre-v2 shape under the legacy parent
// anchor: allocation, then marker and tasks in one AddTasks, optionally dispatching.
func SeedSyntheticForTest(ctx context.Context, runDir string, b runner.Backend, o RunOptions, so SeedOpts) error {
	plan, st, err := seedStage(b, o)
	if err != nil {
		return err
	}
	jid := plan.Judge.ID()
	var ws []work
	for _, c := range so.Cases {
		input, err := RenderInput(c.Packet)
		if err != nil {
			return err
		}
		key, err := synthKeyForTest(jid, c)
		if err != nil {
			return err
		}
		w := work{key: key, req: requestFor(key, input)}
		if w.fp, err = runner.Fingerprint(w.req, st.prof); err != nil {
			return err
		}
		ws = append(ws, w)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return err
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
	a := st.allocation(plan.AnswerPlanID, root, row.InstanceID)
	a.Funding = st.ledger(o)
	if err := d.BindAllocation(a); err != nil {
		return err
	}
	if _, err := rundb.SealAllocation(a, o.now()); err != nil {
		return err
	}
	var specs []rundb.TaskSpec
	if !so.NoMarker {
		specs = append(specs, rundb.TaskSpec{TaskID: "judge-version/" + string(jid), Kind: versionKind, Scope: SyntheticScope, QID: "-", RequestSHA: jid, State: rundb.StateUnrun})
	}
	if so.BindingSHA != "" {
		specs = append(specs, rundb.TaskSpec{TaskID: "judge-cases/" + string(jid), Kind: "judge-synth-cases", Scope: SyntheticScope, QID: "-", RequestSHA: so.BindingSHA, State: rundb.StateUnrun})
	}
	for i, w := range ws {
		specs = append(specs, rundb.TaskSpec{TaskID: w.key, Kind: syntheticKind, Scope: SyntheticScope, Cell: "synthetic", QID: so.Cases[i].Name,
			RequestSHA: ident.SHA256(w.fp), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(specs); err != nil {
		return err
	}
	if !so.Dispatch {
		return nil
	}
	ex := &executor{d: d, cap: &attempt.CaptureBackend{Backend: b, MaxOutputBytes: MaxOutputBytes}, o: o, st: st}
	ch := make(chan work)
	var wg sync.WaitGroup
	for i := 0; i < 1; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := range ch {
				ex.task(ctx, w)
			}
		}()
	}
	for _, w := range ws {
		ch <- w
	}
	close(ch)
	wg.Wait()
	return ex.err()
}

// ForgeFailedAttemptsForTest records n failed attempts with the given error code on the named
// case of the ACTIVE case set, through the real Admit/Finish.
func ForgeFailedAttemptsForTest(runDir string, b runner.Backend, o RunOptions, name string, n int, code string) error {
	_, st, err := seedStage(b, o)
	if err != nil {
		return err
	}
	cases, err := SyntheticCases()
	if err != nil {
		return err
	}
	jid := DefaultIdentity(o.ProfileBytes).ID()
	d, err := rundb.Open(runDir)
	if err != nil {
		return err
	}
	defer d.Close()
	for _, c := range cases {
		if c.Name != name {
			continue
		}
		input, err := RenderInput(c.Packet)
		if err != nil {
			return err
		}
		key, err := synthKeyForTest(jid, c)
		if err != nil {
			return err
		}
		fp, err := runner.Fingerprint(requestFor(key, input), st.prof)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			adm, err := d.Admit(rundb.AdmitIn{TaskID: key, RunnerFP: fp, ReservePico: st.reserve, Now: o.now()})
			if err != nil {
				return err
			}
			if _, err := d.Finish(rundb.FinishIn{AttemptID: adm.AttemptID, ClaimSeq: adm.ClaimSeq, Status: string(rundb.StateFailed), ErrorCode: code,
				Usage: runner.Usage{}, CostKnown: true, Now: o.now()}); err != nil {
				return err
			}
		}
		return nil
	}
	return ident.Fail(ident.CodeUsage, "no such synthetic case")
}

// WithV1PolicyForTest runs fn with the v1 instructions and rubric bytes embedded, so that the real
// BuildPlan/Register/Run write a scope exactly as the v1 binary did (its JudgeID, its requests,
// its packets). The policy variables are restored afterwards. Not safe for parallel tests.
func WithV1PolicyForTest(instr, rubric []byte, fn func()) {
	oi, or := instructions, rubricBytes
	instructions, rubricBytes = string(instr), rubric
	defer func() { instructions, rubricBytes = oi, or }()
	fn()
}

// ResealPlanForTest recomputes JudgePlanID after a test edited the plan, so that a hand-built
// plan (an out-of-range Scheduled, a foreign scope) reaches the checks behind the id check.
func ResealPlanForTest(p JudgePlan) JudgePlan {
	p.JudgePlanID = planID(p)
	return p
}

func RubricSetBytes() []byte     { return append([]byte(nil), rubricBytes...) }
func InputTemplateBytes() []byte { return append([]byte(nil), templateBytes...) }
