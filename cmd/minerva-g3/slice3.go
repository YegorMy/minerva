package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/report"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/experiments/g3/suite"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
	rconfig "aluna/minerva/runner/config"
)

const maxSideFile = 16 << 20

// anthropicKeyEnv is the only variable an Anthropic judge may read its key from. It is never
// ANTHROPIC_API_KEY, which Claude Code itself would pick up.
const anthropicKeyEnv = "MINERVA_ANTHROPIC_API_KEY"

// isAnthropicJudge says whether the judge settings select the Anthropic Messages API. The bytes
// are only classified here; strict parsing and validation happen where they are used.
func isAnthropicJudge(settings []byte) bool {
	var p struct {
		Provider string `json:"provider"`
	}
	return json.Unmarshal(settings, &p) == nil && p.Provider == rconfig.ProviderAnthropic
}

// newJudgeBackend builds the live judge generator for judge run/resume. Tests replace it with
// a fake; the judge runner profile is the exact settings bytes of --judge-profile. An Anthropic
// profile is built directly here (the key is read from its named variable as the very last
// step, by the backend, after every local check); everything else goes the answerer's way.
var newJudgeBackend = func(settings []byte, allowHosted bool) (runner.Backend, error) {
	if !isAnthropicJudge(settings) {
		return newAnswerBackend(settings, allowHosted)
	}
	s, err := rconfig.Parse(settings)
	if err != nil {
		return nil, err
	}
	if s.APIKeyEnv != anthropicKeyEnv {
		return nil, errors.New("an anthropic judge reads its key from " + anthropicKeyEnv + " only")
	}
	return rconfig.New(s, rconfig.Options{AllowHosted: allowHosted})
}

// profileShim lets the funding checks see the effective profile without a key and without a
// backend: it can never generate.
type profileShim struct{ p runner.Profile }

func (s profileShim) Profile() runner.Profile { return s.p }
func (s profileShim) Generate(context.Context, runner.Request) runner.Completion {
	return runner.Completion{Status: runner.StatusFailed, ErrorCode: runner.CodeInvalidRequest}
}

// maxCreditUSD bounds --max-usd: the whole Anthropic credit.
const maxCreditUSD = 100

// judgeFunding validates the funding flags of judge run/resume against the profile kind and
// returns the run options for them. Nothing is read from the environment and nothing is written.
func judgeFunding(name string, f *fset, anthropic bool) (judge.RunOptions, error) {
	o := judge.RunOptions{ProfileBytes: nil, LedgerPath: f.s("ledger")}
	if !anthropic {
		for _, n := range []string{"anthropic-ledger", "max-usd", "price-table"} {
			if f.s(n) != "" {
				return o, fmt.Errorf("%s: --%s belongs to an anthropic judge profile (try --help)", name, n)
			}
		}
		if fs := f.s("funding"); fs != "" && fs != rundb.FundingG3OpenAI {
			return o, fmt.Errorf("%s: --funding %s needs an anthropic judge profile (try --help)", name, fs)
		}
		if o.LedgerPath == "" {
			return o, fmt.Errorf("%s: --ledger is required (try --help)", name)
		}
		return o, nil
	}
	if f.s("funding") != rundb.FundingAnthropic {
		return o, fmt.Errorf("%s: an anthropic judge needs --funding anthropic (try --help)", name)
	}
	if f.s("ledger") != "" {
		return o, fmt.Errorf("%s: --ledger is the G3 budget; an anthropic judge uses --anthropic-ledger only (try --help)", name)
	}
	led := f.s("anthropic-ledger")
	if led == "" || !filepath.IsAbs(led) || filepath.Clean(led) != led {
		return o, fmt.Errorf("%s: --anthropic-ledger must be an absolute clean path (try --help)", name)
	}
	if f.s("max-usd") == "" {
		return o, fmt.Errorf("%s: --max-usd is required for an anthropic judge (try --help)", name)
	}
	capPico, err := pricetable.DecimalUSDToPico(f.s("max-usd"), true)
	if err != nil || capPico <= 0 || capPico > maxCreditUSD*1_000_000_000_000 {
		return o, fmt.Errorf("%s: --max-usd must be a plain decimal amount above 0 and at most %d (try --help)", name, maxCreditUSD)
	}
	if f.s("price-table") == "" {
		return o, fmt.Errorf("%s: --price-table is required for an anthropic judge (try --help)", name)
	}
	pt, err := readLimited(f.s("price-table"), maxReserveBytes, "price table")
	if err != nil {
		return o, err
	}
	o.LedgerPath = ""
	o.Funding, o.StageCapPico, o.PriceTable = rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: led}, capPico, pt
	return o, nil
}

func loadJudgePlan(path string) (judge.JudgePlan, error) {
	var p judge.JudgePlan
	b, err := readLimited(path, maxSideFile, "judge plan")
	if err != nil {
		return p, err
	}
	if err := ident.DecodeJSON(b, &p); err != nil {
		return p, errors.New("judge plan malformed")
	}
	return p, p.Verify()
}

func readJSONFile(path, what string, v any) error {
	b, err := readLimited(path, maxSideFile, what)
	if err != nil {
		return err
	}
	if err := ident.DecodeJSON(b, v); err != nil {
		return errors.New(what + " malformed")
	}
	return nil
}

func readJSONL[T any](path, what string) ([]T, error) {
	b, err := readLimited(path, maxSideFile, what)
	if err != nil {
		return nil, err
	}
	var out []T
	for _, l := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		var v T
		if err := ident.DecodeJSON(l, &v); err != nil {
			return nil, errors.New(what + " malformed")
		}
		out = append(out, v)
	}
	return out, nil
}

// ---- judge run | resume | status ----

func judgeRun(ctx context.Context, resume bool, args []string, stdout, stderr io.Writer) error {
	name := "judge run"
	if resume {
		name = "judge resume"
	}
	f := newFset(name, []string{"root", "split", "freeze-sha", "run", "judge-profile", "key-file", "ledger", "funding", "anthropic-ledger", "max-usd", "price-table"},
		map[string]int{"concurrency": 0}, []string{"allow-hosted", "quiet"})
	if err := f.parse(args, "root", "split", "freeze-sha", "run", "judge-profile", "key-file"); err != nil {
		return err
	}
	jp, err := readLimited(f.s("judge-profile"), maxSettingsBytes, "judge profile")
	if err != nil {
		return err
	}
	anthropic := isAnthropicJudge(jp)
	o, err := judgeFunding(name, f, anthropic)
	if err != nil {
		return err
	}
	o.ProfileBytes = jp
	host, _ := os.Hostname()
	o.Owner, o.Concurrency = fmt.Sprintf("%s:%d", host, os.Getpid()), f.i("concurrency")
	ji, err := buildJudge(ctx, f, false)
	if err != nil {
		return err
	}
	if anthropic {
		// every local check, with the effective profile and without a key, before the key is looked up
		s, perr := rconfig.Parse(jp)
		if perr != nil {
			return fmt.Errorf("judge profile: %w", perr)
		}
		if s.APIKeyEnv != anthropicKeyEnv {
			return errors.New("an anthropic judge reads its key from " + anthropicKeyEnv + " only")
		}
		prof, perr := profileFromSettings(jp)
		if perr != nil {
			return fmt.Errorf("judge profile: %w", perr)
		}
		if verr := judge.Validate(ji.plan, profileShim{prof}, o); verr != nil {
			return verr
		}
	}
	b, err := newJudgeBackend(jp, f.b("allow-hosted"))
	if err != nil {
		return fmt.Errorf("judge backend: %w", err)
	}
	if !resume {
		if err := judge.Register(f.s("run"), b, ji.plan, ji.packets, ji.sel, o); err != nil {
			return err
		}
	}
	if !f.b("quiet") {
		fmt.Fprintf(stderr, "%s: dispatching planned judge tasks through admission\n", name)
	}
	rep, err := judge.Run(ctx, f.s("run"), b, ji.plan, ji.packets, ji.sel, o)
	if eerr := emit(stdout, rep); eerr != nil && err == nil {
		err = eerr
	}
	if err != nil {
		return err
	}
	if n := rep.Total - rep.Yes - rep.No; n > 0 {
		return fmt.Errorf("%d tasks have no verdict", n)
	}
	return nil
}

// judgeSynthetic runs the G12 synthetic critical cases on the real (API) judge through the same
// metered admission and funding as judge run, in their own scope, and writes the result file
// that calibrate --synthetic reads, bound to the judge id and the case set.
func judgeSynthetic(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	const name = "judge synthetic"
	f := newFset(name, []string{"run", "judge-profile", "out", "ledger", "funding", "anthropic-ledger", "max-usd", "price-table", "round"},
		map[string]int{"concurrency": 0}, []string{"allow-hosted", "quiet"})
	if err := f.parse(args, "run", "judge-profile", "out"); err != nil {
		return err
	}
	jp, err := readLimited(f.s("judge-profile"), maxSettingsBytes, "judge profile")
	if err != nil {
		return err
	}
	if !isAnthropicJudge(jp) {
		return fmt.Errorf("%s: only an anthropic judge profile runs synthetic cases here (try --help)", name)
	}
	o, err := judgeFunding(name, f, true)
	if err != nil {
		return err
	}
	if err := notExists(f.s("out")); err != nil {
		return err
	}
	s, perr := rconfig.Parse(jp)
	if perr != nil {
		return fmt.Errorf("judge profile: %w", perr)
	}
	if s.APIKeyEnv != anthropicKeyEnv {
		return errors.New("an anthropic judge reads its key from " + anthropicKeyEnv + " only")
	}
	prof, perr := profileFromSettings(jp)
	if perr != nil {
		return fmt.Errorf("judge profile: %w", perr)
	}
	o.ProfileBytes = jp
	host, _ := os.Hostname()
	o.Owner, o.Concurrency, o.SyntheticRound = fmt.Sprintf("%s:%d", host, os.Getpid()), f.i("concurrency"), f.s("round")
	if verr := judge.ValidateSynthetic(profileShim{prof}, o); verr != nil {
		return verr
	}
	b, err := newJudgeBackend(jp, f.b("allow-hosted"))
	if err != nil {
		return fmt.Errorf("judge backend: %w", err)
	}
	if !f.b("quiet") {
		fmt.Fprintf(stderr, "%s: running the synthetic cases through admission\n", name)
	}
	res, err := judge.RunSyntheticMetered(ctx, f.s("run"), b, o)
	if err != nil {
		return err
	}
	rb, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if err := writeSealed(f.s("out"), append(rb, '\n')); err != nil {
		return err
	}
	return emit(stdout, res)
}

func judgeStatus(args []string, stdout io.Writer) error {
	f := newFset("judge status", []string{"run", "judge-plan"}, nil, nil)
	if err := f.parse(args, "run", "judge-plan"); err != nil {
		return err
	}
	plan, err := loadJudgePlan(f.s("judge-plan"))
	if err != nil {
		return err
	}
	rep, err := judge.Status(f.s("run"), plan)
	if err != nil {
		return err
	}
	return emit(stdout, rep)
}

// ---- calibrate ----

// sealedFiles loads the suite, the answer plan and the selected answers and joins them to the
// judge plan. The exact suite pin must be the sealed plan's.
type joined struct {
	l    *suite.Loaded
	ap   answer.AnswerPlan
	sel  map[string]answer.SelectedAnswer
	plan judge.JudgePlan
}

func join(ctx context.Context, f *fset) (*joined, error) {
	l, err := f.suite(ctx)
	if err != nil {
		return nil, err
	}
	ap, err := answer.LoadPlan(f.s("run"))
	if err != nil {
		return nil, err
	}
	if ap.Suite != l.Pin {
		return nil, ident.Fail(ident.CodeIdentityDrift, "suite pin differs from the sealed answer plan")
	}
	plan, err := loadJudgePlan(f.s("judge-plan"))
	if err != nil {
		return nil, err
	}
	if plan.AnswerPlanID != ap.PlanID {
		return nil, ident.Fail(ident.CodeIdentityDrift, "judge plan of another answer plan")
	}
	sel, err := answer.Selected(f.s("run"))
	if err != nil {
		return nil, err
	}
	return &joined{l, ap, sel, plan}, nil
}

func cmdCalibrate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := newFset("calibrate", []string{"root", "split", "freeze-sha", "run", "judge-plan", "owner-labels", "synthetic", "sonnet-labels", "defects", "out"}, nil, []string{"quiet"})
	if err := f.parse(args, "root", "split", "freeze-sha", "run", "judge-plan", "owner-labels", "synthetic"); err != nil {
		return err
	}
	if f.s("out") != "" {
		if err := notExists(f.s("out")); err != nil {
			return err
		}
	}
	j, err := join(ctx, f)
	if err != nil {
		return err
	}
	in := judge.CalibrationInput{Plan: j.plan, Sample: j.plan.O2, Meta: map[string]judge.StratumMeta{}}
	if in.Outcomes, err = judge.Outcomes(f.s("run"), j.plan); err != nil {
		return err
	}
	task := map[string]answer.PlanTask{}
	for _, t := range j.ap.Tasks {
		task[t.TaskID] = t
	}
	for _, lk := range j.plan.Links {
		t := task[lk.TaskID]
		cat, _ := j.l.Category(t.Question)
		g, _ := j.l.Gold(t.Question)
		in.Meta[lk.BlindID] = judge.StratumMeta{Cell: lk.Cell, Category: cat, Answerability: g.Answerability, Abstained: j.sel[lk.TaskID].Output.Abstained}
	}
	if in.Owner, err = readJSONL[judge.OwnerLabel](f.s("owner-labels"), "owner labels"); err != nil {
		return err
	}
	if f.s("sonnet-labels") != "" {
		if in.Sonnet, err = readJSONL[judge.SonnetLabel](f.s("sonnet-labels"), "sonnet labels"); err != nil {
			return err
		}
	}
	if err := readJSONFile(f.s("synthetic"), "synthetic result", &in.Synthetic); err != nil {
		return err
	}
	if f.s("defects") != "" {
		if err := readJSONFile(f.s("defects"), "rubric dispositions", &in.Defects); err != nil {
			return err
		}
	}
	cal, err := judge.Calibrate(in)
	if err != nil {
		return err
	}
	if f.s("out") != "" {
		b, _ := json.Marshal(cal)
		if err := writeSealed(f.s("out"), b); err != nil {
			return err
		}
	}
	return emit(stdout, cal)
}

// ---- compare | report ----

type reportInputs struct {
	snap report.ExecutionSnapshot
	plan *judge.JudgePlan
	outs []judge.Outcome
	cov  []report.CoverageRow
	pol  report.ComparisonPolicy
}

func reportFlags(name string, extra ...string) *fset {
	strs := append([]string{"run", "judge-plan", "calibration", "stages", "guardrails", "root", "split", "freeze-sha"}, extra...)
	return newFset(name, strs, nil, []string{"quiet"})
}

func loadReport(ctx context.Context, f *fset) (*reportInputs, error) {
	suiteGiven := f.s("root") != "" || f.s("split") != "" || f.s("freeze-sha") != ""
	if suiteGiven && (f.s("root") == "" || f.s("split") == "" || f.s("freeze-sha") == "") {
		return nil, errors.New(f.name + ": --root, --split and --freeze-sha go together (try --help)")
	}
	var extra report.StageInputs
	if f.s("stages") != "" {
		if err := readJSONFile(f.s("stages"), "stage costs", &extra.Stage); err != nil {
			return nil, err
		}
	}
	if f.s("guardrails") != "" {
		if err := readJSONFile(f.s("guardrails"), "guardrail dispositions", &extra.Guardrails); err != nil {
			return nil, err
		}
	}
	if f.s("calibration") != "" {
		if err := readJSONFile(f.s("calibration"), "calibration", &extra.Calibration); err != nil {
			return nil, err
		}
	}
	in := &reportInputs{}
	var err error
	if f.s("judge-plan") != "" {
		p, err := loadJudgePlan(f.s("judge-plan"))
		if err != nil {
			return nil, err
		}
		in.plan = &p
		extra.ExpectedJudgeID = p.Judge.ID()
	}
	if in.snap, err = report.LoadSnapshot(f.s("run"), extra); err != nil {
		return nil, err
	}
	in.pol = report.DefaultPolicy(in.snap.Plan)
	if in.plan != nil {
		if in.plan.AnswerPlanID != in.snap.Plan.PlanID {
			return nil, ident.Fail(ident.CodeIdentityDrift, "judge plan of another answer plan")
		}
		if in.outs, err = judge.Outcomes(f.s("run"), *in.plan); err != nil {
			return nil, err
		}
	}
	if suiteGiven {
		l, err := f.suite(ctx)
		if err != nil {
			return nil, err
		}
		if in.snap.Plan.Suite != l.Pin {
			return nil, ident.Fail(ident.CodeIdentityDrift, "suite pin differs from the sealed answer plan")
		}
		sel := map[string]answer.SelectedAnswer{}
		for _, t := range in.snap.Tasks {
			if t.Selected != nil {
				sel[t.TaskID] = *t.Selected
			}
		}
		in.cov, err = report.CoverageRows(f.s("run"), in.snap.Plan, sel, func(id string) (suite.Gold, bool) { return l.Gold(question.OpaqueID(id)) })
		if err != nil {
			return nil, err
		}
	}
	return in, nil
}

func (in *reportInputs) build() (report.Report, error) {
	if in.plan == nil {
		return report.Execution(in.pol, in.snap)
	}
	return report.Compare(in.pol, in.snap, *in.plan, in.outs, in.cov)
}

func cmdCompare(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := reportFlags("compare")
	if err := f.parse(args, "run", "judge-plan"); err != nil {
		return err
	}
	in, err := loadReport(ctx, f)
	if err != nil {
		return err
	}
	rep, err := in.build()
	if err != nil {
		return err
	}
	return emit(stdout, rep)
}

// reportSynthetic is report for a standalone synthetic run (no answer plan): the budget state of the
// synthetic scope and, with --settle, its explicit settlement in the recorded Anthropic ledger.
// --ledger (the G3 budget) is refused: nothing here may touch it.
func reportSynthetic(f *fset, stdout, stderr io.Writer) error {
	for _, n := range []string{"judge-plan", "calibration", "stages", "guardrails", "root", "split", "freeze-sha", "ledger"} {
		if f.s(n) != "" {
			return fmt.Errorf("report: --%s does not apply to a standalone synthetic run (try --help)", n)
		}
	}
	if f.s("anthropic-ledger") != "" && !f.b("settle") {
		return errors.New("report: --anthropic-ledger only checks a settlement; it needs --settle (try --help)")
	}
	build := func() ([]byte, error) {
		r, err := report.LoadSyntheticReport(f.s("run"))
		if err != nil {
			return nil, err
		}
		return json.Marshal(r)
	}
	if f.b("settle") {
		if !f.b("quiet") {
			fmt.Fprintln(stderr, "report: closing the synthetic allocation (idempotent)")
		}
		if _, err := report.SettleSynthetic(f.s("run"), f.s("anthropic-ledger"), time.Now(), build); err != nil {
			return err
		}
	}
	r, err := report.LoadSyntheticReport(f.s("run"))
	if err != nil {
		return err
	}
	if f.b("settle") {
		b, _ := json.Marshal(r)
		fmt.Fprintf(stderr, "report: settled, report_sha256 %s\n", ident.HashBytes(b))
	}
	return emit(stdout, r)
}

func cmdReport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := reportFlags("report", "ledger", "anthropic-ledger")
	f.bools["settle"] = f.fs.Bool("settle", false, "")
	if err := f.parse(args, "run"); err != nil {
		return err
	}
	if report.IsStandaloneSynthetic(f.s("run")) {
		return reportSynthetic(f, stdout, stderr)
	}
	if f.b("settle") != (f.s("ledger") != "") {
		return errors.New("report: --settle and --ledger go together (try --help)")
	}
	if f.s("anthropic-ledger") != "" && !f.b("settle") {
		return errors.New("report: --anthropic-ledger only checks a settlement; it needs --settle (try --help)")
	}
	build := func() (report.Report, error) {
		in, err := loadReport(ctx, f)
		if err != nil {
			return report.Report{}, err
		}
		return in.build()
	}
	if f.b("settle") {
		if !f.b("quiet") {
			fmt.Fprintln(stderr, "report: closing the allocations (idempotent)")
		}
		_, err := report.SettleFunded(f.s("run"), f.s("ledger"), f.s("anthropic-ledger"), time.Now(), func() ([]byte, error) {
			r, err := build()
			if err != nil {
				return nil, err
			}
			return json.Marshal(r)
		})
		if err != nil {
			return err
		}
	}
	rep, err := build()
	if err != nil {
		return err
	}
	if f.b("settle") {
		b, _ := json.Marshal(rep)
		fmt.Fprintf(stderr, "report: settled, report_sha256 %s\n", ident.HashBytes(b))
	}
	return emit(stdout, rep)
}
