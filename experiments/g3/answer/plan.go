package answer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/runner"
)

const (
	planFile     = "PLAN.json"
	maxPlanBytes = 16 << 20
)

func (in PlanInput) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}

func (in PlanInput) normalized() (PlanInput, error) {
	if in.Budget.Scope == "" {
		in.Budget.Scope = DefaultBudgetScope
	}
	if in.Budget.Stage == "" {
		in.Budget.Stage = DefaultStage
	}
	if in.Budget.Billing == "" {
		in.Budget.Billing = rundb.BillingMetered
	}
	if in.Budget.TotalCapPico == 0 {
		in.Budget.TotalCapPico = 40_000_000_000_000
	}
	a := in.Attempts
	switch {
	case len(in.Cells) == 0 || len(in.Questions) == 0,
		a.MaxAttempts < 1 || a.MaxAttempts > 2, a.Concurrency < 1 || a.Concurrency > 2, a.Timeout <= 0,
		in.Budget.StageCapPico < 0 || in.Budget.CallsCap < 1,
		in.Budget.Billing == rundb.BillingMetered && in.Budget.StageCapPico == 0,
		in.Profile.MaxOutputTokens != MaxOutputTokens:
		return in, ident.Fail(ident.CodeUsage, "plan input")
	}
	return in, nil
}

type extraDoc struct {
	Policy, Instructions, Schema, Profile, Reserve, Code, Renderer ident.SHA256
	Timeout                                                        time.Duration
	Concurrency                                                    int
	Backoff                                                        []time.Duration
	Suite                                                          question.SuitePin
}

func planExtra(p AnswerPlan) string {
	b, _ := json.Marshal(extraDoc{p.Policy, p.InstructionsSHA, p.SchemaSHA, p.ProfileSHA, p.AnswerReserveSHA, p.CodeSHA, p.RendererVersionSHA,
		p.Attempts.Timeout, p.Attempts.Concurrency, p.Attempts.Backoff, p.Suite})
	return string(b)
}

func retryStrings(p AttemptPolicy) []string {
	out := make([]string, len(p.Retry))
	for i, c := range p.Retry {
		out[i] = string(c)
	}
	return out
}

func (p AnswerPlan) scope() string { return p.Budget.Scope }

func (p AnswerPlan) runSpec() rundb.RunSpec {
	alloc := rundb.Allocation{Scope: p.Budget.Scope, Stage: p.Budget.Stage, CapPico: p.Budget.StageCapPico, CallsCap: p.Budget.CallsCap,
		Binding: rundb.ExecBinding{ParentPlanID: p.PlanID}}
	return rundb.RunSpec{Scope: p.Budget.Scope, Kind: "answer", PlanSHA: p.PlanID, AllocationID: alloc.ID(), StageCapPico: p.Budget.StageCapPico,
		CallsCap: p.Budget.CallsCap, Billing: p.Budget.Billing, MaxAttempts: p.Attempts.MaxAttempts, Retry: retryStrings(p.Attempts), Extra: planExtra(p)}
}

// allocation is the aggregate allocation of the plan bound to one execution DB.
func (p AnswerPlan) allocation(root, instance string) rundb.Allocation {
	return rundb.Allocation{Scope: p.Budget.Scope, Stage: p.Budget.Stage, CapPico: p.Budget.StageCapPico, CallsCap: p.Budget.CallsCap,
		Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "run-" + string(p.PlanID)[:16], InstanceID: instance, ParentPlanID: p.PlanID}}
}

func planBytes(p AnswerPlan) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func planID(p AnswerPlan) (ident.SHA256, error) {
	p.PlanID = ""
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return ident.HashBytes(append([]byte("g3-answer-plan/1\n"), b...)), nil
}

// RequestFor builds the logical request of a task. The attempt id is set at dispatch.
func RequestFor(taskID, input string) runner.Request {
	return runner.Request{TaskID: taskID, AttemptID: "plan", Instructions: instructions, Input: input, Schema: SchemaBytes(),
		Limits: runner.Limits{MaxInputBytes: MaxInputBytes, MaxOutputBytes: MaxOutputBytes, MaxOutputTokens: MaxOutputTokens}}
}

func hashQuery(q string) ident.SHA256 { return ident.HashBytes([]byte(q)) }

// Prepare builds the plan from the durable retrieval stage without writing anything. Every
// planned task keeps its row: retrieval failures and oversize inputs become retrieval_failed
// rows. A task whose retrieval never ran cannot be planned (the denominator is never shrunk).
func Prepare(runDir string, in PlanInput) (AnswerPlan, Preflight, error) {
	in, err := in.normalized()
	if err != nil {
		return AnswerPlan{}, Preflight{}, err
	}
	var reserve int64
	if in.Budget.Billing == rundb.BillingMetered {
		if reserve, err = ReserveFor(in.Reserve, in.Profile); err != nil {
			return AnswerPlan{}, Preflight{}, err
		}
	}
	if len(in.Questions) != in.Suite.Denominator {
		return AnswerPlan{}, Preflight{}, ident.Fail(ident.CodeDenominator, "questions differ from the suite denominator")
	}
	seenCell := map[store.CellKey]bool{}
	for _, c := range in.Cells {
		if seenCell[c.Cell] {
			return AnswerPlan{}, Preflight{}, ident.Fail(ident.CodeDuplicateID, "cell")
		}
		seenCell[c.Cell] = true
	}
	var keys []store.CellKey
	for _, c := range in.Cells {
		keys = append(keys, c.Cell)
	}
	if !cellSetOK(in.Suite.Split, keys) {
		return AnswerPlan{}, Preflight{}, ident.Fail(ident.CodeDenominator, "the cell set does not match the split's schedule")
	}
	qs := map[question.OpaqueID]question.Question{}
	for _, q := range in.Questions {
		if _, dup := qs[q.ID]; dup {
			return AnswerPlan{}, Preflight{}, ident.Fail(ident.CodeDuplicateID, "question")
		}
		qs[q.ID] = q
	}
	cells := append([]CellInput(nil), in.Cells...)
	sort.Slice(cells, func(i, j int) bool { return CellName(cells[i].Cell) < CellName(cells[j].Cell) })
	plan := AnswerPlan{Policy: in.PolicyID, InstructionsSHA: InstructionsSHA(), SchemaSHA: SchemaSHA(), ProfileSHA: ident.HashBytes(in.ProfileBytes),
		AnswerReserveSHA: ident.HashBytes(in.Reserve), CodeSHA: in.CodeSHA, RendererVersionSHA: RendererVersionSHA(), Suite: in.Suite, Attempts: in.Attempts,
		Budget: BudgetPin{Scope: in.Budget.Scope, Stage: in.Budget.Stage, StageCapPico: in.Budget.StageCapPico, CallsCap: in.Budget.CallsCap, Billing: in.Budget.Billing}}
	var pf Preflight
	for _, c := range cells {
		if !c.Cell.Valid() {
			return AnswerPlan{}, pf, ident.Fail(ident.CodeUsage, "cell")
		}
		for _, q := range in.Questions {
			id := TaskIDFor(CellName(c.Cell), string(q.ID))
			row := PlanTask{TaskID: id, Cell: c.Cell, Question: q.ID, StoreID: c.StoreID}
			state, err := retrieve.StateOf(runDir, id)
			if err != nil {
				return AnswerPlan{}, pf, err
			}
			switch state {
			case retrieve.TaskUnrun:
				return AnswerPlan{}, pf, ident.Fail(ident.CodeRetrievalFailed, "retrieval missing for "+id)
			case retrieve.TaskFailed:
				f, err := retrieve.LoadFailure(runDir, id)
				if err != nil {
					return AnswerPlan{}, pf, err
				}
				if f.StoreID != c.StoreID || f.PolicyID != in.PolicyID || f.Question != q.ID || f.QuerySHA != hashQuery(q.Query) {
					return AnswerPlan{}, pf, ident.Fail(ident.CodeIdentityDrift, "retrieval failure "+id)
				}
				row.State, row.Reason = StateRetrievalFailed, ident.CodeRetrievalFailed
				pf.RetrievalFailed++
			default:
				pc, rec, err := retrieve.LoadRecord(runDir, id)
				if err != nil {
					return AnswerPlan{}, pf, err
				}
				if rec.StoreID != c.StoreID || rec.PolicyID != in.PolicyID || rec.Question != q.ID || rec.QuerySHA != hashQuery(q.Query) {
					return AnswerPlan{}, pf, ident.Fail(ident.CodeIdentityDrift, "retrieval record "+id)
				}
				row.PayloadSHA = pc.PayloadSHA
				input, err := RenderInput(q.Query, pc.Payload)
				if err != nil || fullInputBytes(input) > MaxInputBytes {
					row.State, row.Reason = StateRetrievalFailed, ident.CodePreflightSize
					pf.RetrievalFailed++
					pf.Oversize++
					break
				}
				fp, err := runner.Fingerprint(RequestFor(id, input), in.Profile)
				if err != nil {
					return AnswerPlan{}, pf, ident.Fail(ident.CodeUsage, "request "+id)
				}
				row.RunnerFP, row.RequestSHA, row.ReservePico, row.State = fp, ident.SHA256(fp), reserve, StateUnrun
				pf.Dispatchable++
			}
			plan.Tasks = append(plan.Tasks, row)
		}
	}
	sort.Slice(plan.Tasks, func(i, j int) bool { return plan.Tasks[i].TaskID < plan.Tasks[j].TaskID })
	id, err := planID(plan)
	if err != nil {
		return AnswerPlan{}, pf, err
	}
	plan.PlanID = id
	pf.Tasks, pf.ReservePico, pf.StageCapPico = len(plan.Tasks), reserve, in.Budget.StageCapPico
	pf.WorstCasePico = int64(pf.Dispatchable) * int64(in.Attempts.MaxAttempts) * reserve
	return plan, pf, nil
}

// writeSealed creates path atomically with mode 0444 and never overwrites it.
func writeSealed(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp-%d", filepath.Base(path), os.Getpid()))
	if err := artifact.WriteFileSync(tmp, data); err != nil {
		return ident.Fail(ident.CodeUnreadable, filepath.Base(path))
	}
	defer os.Remove(tmp)
	if err := os.Chmod(tmp, 0o444); err != nil {
		return ident.Fail(ident.CodeUnreadable, filepath.Base(path))
	}
	if err := os.Link(tmp, path); err != nil {
		return ident.Fail(ident.CodeExists, filepath.Base(path))
	}
	return artifact.SyncDir(dir)
}

// Seal writes run.db with every task, the allocation line, and last PLAN.json (0444, atomic,
// never overwritten). Refused plans (worst case over the stage cap, calls cap, drift, missing
// retrieval) write nothing. A crash between steps is repaired by sealing again.
func Seal(ctx context.Context, runDir string, in PlanInput) (AnswerPlan, error) {
	in, err := in.normalized()
	if err != nil {
		return AnswerPlan{}, err
	}
	if _, err := os.Lstat(filepath.Join(runDir, planFile)); err == nil {
		return AnswerPlan{}, ident.Fail(ident.CodeExists, planFile)
	}
	plan, pf, err := Prepare(runDir, in)
	if err != nil {
		return AnswerPlan{}, err
	}
	if in.Budget.Billing == rundb.BillingMetered && pf.WorstCasePico > in.Budget.StageCapPico {
		return AnswerPlan{}, ident.Fail(ident.CodeBudget, fmt.Sprintf("worst case %d pico exceeds the stage cap %d", pf.WorstCasePico, in.Budget.StageCapPico))
	}
	if pf.Dispatchable*in.Attempts.MaxAttempts > in.Budget.CallsCap {
		return AnswerPlan{}, ident.Fail(ident.CodeBudget, "calls cap below the attempt budget")
	}
	if err := ctx.Err(); err != nil {
		return AnswerPlan{}, err
	}
	if in.Budget.Billing == rundb.BillingMetered && in.Budget.LedgerPath == "" {
		return AnswerPlan{}, ident.Fail(ident.CodeBudget, "a metered run needs the aggregate ledger for its allocation")
	}
	root, err := filepath.Abs(runDir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return AnswerPlan{}, ident.Fail(ident.CodeUnreadable, "run directory")
	}
	_, dbExisted := os.Lstat(filepath.Join(runDir, "run.db"))
	d, err := rundb.Open(runDir)
	if err != nil {
		return AnswerPlan{}, err
	}
	fail := func(err error) (AnswerPlan, error) {
		d.Close()
		if dbExisted != nil { // we created it: leave nothing behind
			for _, s := range []string{"", "-wal", "-shm"} {
				os.Remove(filepath.Join(runDir, "run.db"+s))
			}
		}
		return AnswerPlan{}, err
	}
	spec := plan.runSpec()
	row, err := d.EnsureRun(spec)
	if err != nil {
		return fail(err)
	}
	specs := make([]rundb.TaskSpec, len(plan.Tasks))
	for i, t := range plan.Tasks {
		specs[i] = rundb.TaskSpec{TaskID: t.TaskID, Kind: "answer", Scope: spec.Scope, Cell: CellName(t.Cell), QID: string(t.Question), RequestSHA: t.RequestSHA, State: t.State}
	}
	if err := d.AddTasks(specs); err != nil {
		return fail(err)
	}
	if in.Budget.LedgerPath != "" {
		a := plan.allocation(root, row.InstanceID)
		a.Funding = rundb.Funding{LedgerPath: in.Budget.LedgerPath, TotalCapPico: in.Budget.TotalCapPico}
		if _, err := rundb.SealAllocation(a, in.now()); err != nil {
			return fail(err)
		}
	}
	d.Close()
	b, err := planBytes(plan)
	if err != nil {
		return AnswerPlan{}, err
	}
	if err := writeSealed(filepath.Join(runDir, planFile), b); err != nil {
		return AnswerPlan{}, err
	}
	return plan, nil
}

// LoadPlan reads PLAN.json and verifies that it is canonical and that its PlanID matches.
func LoadPlan(runDir string) (AnswerPlan, error) {
	var p AnswerPlan
	b, err := ident.ReadBounded(runDir, planFile, maxPlanBytes)
	if err != nil {
		return p, err
	}
	if err := ident.DecodeJSON(b, &p); err != nil {
		return p, err
	}
	canon, err := planBytes(p)
	id, err2 := planID(p)
	if err != nil || err2 != nil || !bytes.Equal(canon, b) || id != p.PlanID {
		return p, ident.Fail(ident.CodeHashMismatch, planFile)
	}
	return p, nil
}

// cellSetOK: cal is exactly the five cal cells; eval is the five cells, raw plus both hybrid cells, or
// (older shape) raw plus the memory and hybrid cells of one extractor. Any other split name is a synthetic test split and may hold any unique cells;
// the CLI refuses such names, and CheckSchedule refuses them for judging.
func cellSetOK(split string, cells []store.CellKey) bool {
	set := map[store.CellKey]bool{}
	for _, c := range cells {
		set[c] = true
	}
	switch split {
	case "cal":
		for _, c := range store.CalCells() {
			if !set[c] {
				return false
			}
		}
		return len(cells) == len(store.CalCells())
	case "eval":
		// the owner's schedule: the five cells, or raw plus both hybrid cells when the budget forces it
		if len(cells) == len(store.CalCells()) {
			ok := true
			for _, c := range store.CalCells() {
				ok = ok && set[c]
			}
			if ok {
				return true
			}
		}
		raw := store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}
		ht, hl := store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtTerra}, store.CellKey{Arm: store.ArmHybrid, Extractor: store.ExtLuna}
		if len(cells) == 3 && set[raw] && set[ht] && set[hl] {
			return true
		}
		if len(cells) != 3 || !set[store.CellKey{Arm: store.ArmRaw, Extractor: store.ExtNone}] {
			return false
		}
		for _, x := range []store.Extractor{store.ExtTerra, store.ExtLuna} {
			if set[store.CellKey{Arm: store.ArmMemory, Extractor: x}] && set[store.CellKey{Arm: store.ArmHybrid, Extractor: x}] {
				return true
			}
		}
		return false
	}
	return true
}

// CheckSchedule verifies that a plan is a production schedule: a cal or eval split, the
// split's cell set, and every question in every cell (failed rows included). Judging and
// reports refuse anything else.
func (p AnswerPlan) CheckSchedule() error {
	if p.Suite.Split != "cal" && p.Suite.Split != "eval" {
		return ident.Fail(ident.CodeSplitMismatch, "not a production split")
	}
	per := map[store.CellKey]int{}
	for _, t := range p.Tasks {
		per[t.Cell]++
	}
	var keys []store.CellKey
	for c, n := range per {
		if n != p.Suite.Denominator {
			return ident.Fail(ident.CodeDenominator, "cell does not hold every question")
		}
		keys = append(keys, c)
	}
	if !cellSetOK(p.Suite.Split, keys) {
		return ident.Fail(ident.CodeDenominator, "cell set")
	}
	return nil
}
