package g3

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"

	"aluna/minerva"
	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/retrieve"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/experiments/g3/suite"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
	rconfig "aluna/minerva/runner/config"
)

const (
	maxSettingsBytes = 64 << 10
	maxReserveBytes  = 1 << 20
)

// profileFromSettings derives the runner profile of an answerer settings file without a key
// and without any network call (a dummy environment satisfies the key lookup). Tests may
// replace it.
var profileFromSettings = func(settings []byte) (runner.Profile, error) {
	s, err := rconfig.Parse(settings)
	if err != nil {
		return runner.Profile{}, err
	}
	switch s.Provider {
	case rconfig.ProviderOpenAICompatible:
		b, err := rconfig.New(s, rconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "unused", true }})
		if err != nil {
			return runner.Profile{}, err
		}
		return b.Profile(), nil
	case rconfig.ProviderAnthropic:
		// the effective profile only: a dummy value satisfies the key lookup, nothing is sent
		b, err := rconfig.New(s, rconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "unused", true }})
		if err != nil {
			return runner.Profile{}, err
		}
		return b.Profile(), nil
	case rconfig.ProviderClaudeCLI:
		return rconfig.ClaudeCLIProfile(s)
	}
	return runner.Profile{}, errors.New("unsupported provider for the answer profile")
}

// newAnswerBackend builds the live generator for run/resume; hosted endpoints need allowHosted.
// Tests replace it with a fake.
var newAnswerBackend = func(settings []byte, allowHosted bool) (runner.Backend, error) {
	s, err := rconfig.Parse(settings)
	if err != nil {
		return nil, err
	}
	return rconfig.New(s, rconfig.Options{AllowHosted: allowHosted})
}

// codeSHA identifies the harness build (VCS revision when the binary carries it).
func codeSHA() ident.SHA256 {
	rev, mod := "dev", ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				mod = s.Value
			}
		}
	}
	return ident.HashBytes([]byte("g3-code/1\n" + rev + "\n" + mod))
}

// ---- flag plumbing for the slice 2 commands ----

type fset struct {
	fs    *flag.FlagSet
	strs  map[string]*string
	ints  map[string]*int
	bools map[string]*bool
	name  string
}

func newFset(name string, strs []string, ints map[string]int, bools []string) *fset {
	f := &fset{fs: flag.NewFlagSet(name, flag.ContinueOnError), strs: map[string]*string{}, ints: map[string]*int{}, bools: map[string]*bool{}, name: name}
	f.fs.SetOutput(io.Discard)
	for _, n := range strs {
		f.strs[n] = f.fs.String(n, "", "")
	}
	for n, d := range ints {
		f.ints[n] = f.fs.Int(n, d, "")
	}
	for _, n := range bools {
		f.bools[n] = f.fs.Bool(n, false, "")
	}
	return f
}

func (f *fset) parse(args []string, required ...string) error {
	if err := f.fs.Parse(args); err != nil {
		return fmt.Errorf("%s: %v (try --help)", f.name, err)
	}
	if f.fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument (try --help)", f.name)
	}
	for _, r := range required {
		if *f.strs[r] == "" {
			return fmt.Errorf("%s: --%s is required (try --help)", f.name, r)
		}
	}
	return nil
}

func (f *fset) s(n string) string { return *f.strs[n] }

// set reports whether the flag was given on the command line (a default is not "given").
func (f *fset) set(n string) bool {
	given := false
	f.fs.Visit(func(x *flag.Flag) { given = given || x.Name == n })
	return given
}
func (f *fset) i(n string) int  { return *f.ints[n] }
func (f *fset) b(n string) bool { return *f.bools[n] }

var suiteFlags = []string{"root", "split", "freeze-sha"}

func (f *fset) suite(ctx context.Context) (*suite.Loaded, error) {
	return suite.Open(ctx, f.s("root"), f.s("split"), ident.SHA256(f.s("freeze-sha")))
}

func subcommand(name string, args []string, subs ...string) (string, []string, error) {
	if len(args) == 0 {
		return "", nil, fmt.Errorf("%s: subcommand required: %s (try --help)", name, strings.Join(subs, ", "))
	}
	for _, s := range subs {
		if args[0] == s {
			return s, args[1:], nil
		}
	}
	return "", nil, fmt.Errorf("%s: unknown subcommand %q (try --help)", name, args[0])
}

func readLimited(path string, max int64, what string) ([]byte, error) {
	b, err := artifact.ReadFileLimited(path, max)
	if err != nil {
		return nil, errors.New(what + " unreadable")
	}
	return b, nil
}

// ---- answer ----

func cmdAnswer(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub, rest, err := subcommand("answer", args, "plan", "seal", "run", "resume", "status")
	if err != nil {
		return err
	}
	switch sub {
	case "plan", "seal":
		return answerPlanSeal(ctx, sub == "seal", rest, stdout, stderr)
	case "status":
		f := newFset("answer status", nil, nil, nil)
		f.strs["run"] = f.fs.String("run", "", "")
		if err := f.parse(rest, "run"); err != nil {
			return err
		}
		rep, err := answer.Status(f.s("run"))
		if err != nil {
			return err
		}
		return emit(stdout, reportJSON(rep))
	}
	return answerRun(ctx, rest, stdout, stderr)
}

func reportJSON(r answer.RunReport) map[string]any {
	return map[string]any{"total": r.Total, "accepted": r.Accepted, "failed": r.Failed, "protocol_error": r.ProtocolError, "unknown": r.Unknown, "unrun": r.Unrun,
		"retrieval_failed": r.RetrievalFailed, "budget_blocked": r.BudgetBlocked, "calls": r.Calls, "settled_pico": r.Exposure.SettledPico,
		"unknown_reserve_pico": r.Exposure.UnknownReservePico, "open_reserve_pico": r.Exposure.OpenReservePico, "allocation_state": r.AllocationState}
}

func planInput(ctx context.Context, f *fset) (answer.PlanInput, error) {
	var in answer.PlanInput
	l, err := f.suite(ctx)
	if err != nil {
		return in, err
	}
	if l.Pin.Split != "cal" && l.Pin.Split != "eval" {
		return in, ident.Fail(ident.CodeSplitMismatch, "answer plans exist for cal and eval only")
	}
	var ids []store.StoreIndexIdentity
	seen := map[store.CellKey]bool{}
	for _, path := range strings.Split(f.s("identity"), ",") {
		id, err := readIdentity(path)
		if err != nil {
			return in, err
		}
		if id.Split != l.Pin.Split || id.ScopeSHA != l.Pin.ScopeSHA {
			return in, ident.Fail(ident.CodeScopeMismatch, "identity")
		}
		if seen[id.Cell] {
			return in, ident.Fail(ident.CodeDuplicateID, "cell")
		}
		seen[id.Cell] = true
		ids = append(ids, id)
	}
	if err := store.SameCorpus(ids...); err != nil {
		return in, err
	}
	pb, err := readLimited(f.s("profile"), maxSettingsBytes, "profile settings")
	if err != nil {
		return in, err
	}
	prof, err := profileFromSettings(pb)
	if err != nil {
		return in, fmt.Errorf("profile settings: %w", err)
	}
	billing := rundb.Billing(f.s("billing"))
	var reserve []byte
	if billing == rundb.BillingMetered {
		if f.s("reserve") == "" {
			return in, errors.New("answer: --reserve is required for metered billing (try --help)")
		}
		if reserve, err = readLimited(f.s("reserve"), maxReserveBytes, "answer reserve"); err != nil {
			return in, err
		}
	}
	capPico, err := pricetable.DecimalUSDToPico(f.s("cap-usd"), true)
	if err != nil {
		return in, errors.New("--cap-usd is not a plain decimal amount")
	}
	totalPico, err := pricetable.DecimalUSDToPico(f.s("total-cap-usd"), true)
	if err != nil {
		return in, errors.New("--total-cap-usd is not a plain decimal amount")
	}
	if billing != rundb.BillingMetered {
		capPico = 0
	}
	for _, id := range ids {
		in.Cells = append(in.Cells, answer.CellInput{Cell: id.Cell, StoreID: id.ID()})
	}
	in.Suite, in.Questions, in.PolicyID = l.Pin, l.Questions(), retrieve.DefaultH1().ID()
	in.Profile, in.ProfileBytes, in.Reserve, in.CodeSHA = prof, pb, reserve, codeSHA()
	scope := answer.DefaultBudgetScope
	if l.Pin.Split == "eval" { // the eval run has its own answer allocation next to the cal one in a shared ledger
		scope = answer.EvalBudgetScope
	}
	in.Budget = answer.BudgetInput{Scope: scope, Stage: answer.DefaultStage, StageCapPico: capPico, CallsCap: f.i("calls-cap"),
		Billing: billing, LedgerPath: f.s("ledger"), TotalCapPico: totalPico}
	in.Attempts = answer.DefaultAttemptPolicy()
	return in, nil
}

func planFlags(name string) *fset {
	f := newFset(name, []string{"root", "split", "freeze-sha", "identity", "run", "profile", "reserve", "ledger", "cap-usd", "total-cap-usd", "billing"},
		map[string]int{"calls-cap": 470}, []string{"quiet"})
	*f.strs["cap-usd"], *f.strs["total-cap-usd"], *f.strs["billing"] = "3", "40", string(rundb.BillingMetered)
	return f
}

func answerPlanSeal(ctx context.Context, seal bool, args []string, stdout, stderr io.Writer) error {
	name := "answer plan"
	if seal {
		name = "answer seal"
	}
	f := planFlags(name)
	if err := f.parse(args, "root", "split", "freeze-sha", "identity", "run", "profile"); err != nil {
		return err
	}
	if !seal && f.s("ledger") != "" {
		return errors.New("answer plan: --ledger is only for seal (plan writes nothing)")
	}
	in, err := planInput(ctx, f)
	if err != nil {
		return err
	}
	runDir := f.s("run")
	if !seal {
		plan, pf, err := answer.Prepare(runDir, in)
		if err != nil {
			return err
		}
		out := map[string]any{"split": plan.Suite.Split, "denominator": plan.Suite.Denominator, "tasks": pf.Tasks, "dispatchable": pf.Dispatchable,
			"retrieval_failed": pf.RetrievalFailed, "preflight_oversize": pf.Oversize, "reserve_pico": pf.ReservePico, "worst_case_pico": pf.WorstCasePico,
			"stage_cap_pico": pf.StageCapPico, "calls_cap": in.Budget.CallsCap, "plan_id": plan.PlanID,
			"would_seal": (pf.WorstCasePico <= pf.StageCapPico || in.Budget.Billing != rundb.BillingMetered) && pf.Dispatchable*in.Attempts.MaxAttempts <= in.Budget.CallsCap}
		return emit(stdout, out)
	}
	if !f.b("quiet") {
		fmt.Fprintln(stderr, "answer seal: planning and sealing")
	}
	plan, err := answer.Seal(ctx, runDir, in)
	if err != nil {
		return err
	}
	return emit(stdout, map[string]any{"plan_id": plan.PlanID, "tasks": len(plan.Tasks), "stage_cap_pico": plan.Budget.StageCapPico, "calls_cap": plan.Budget.CallsCap,
		"profile_sha256": plan.ProfileSHA, "answer_reserve_sha256": plan.AnswerReserveSHA, "instructions_sha256": plan.InstructionsSHA, "schema_sha256": plan.SchemaSHA,
		"code_sha256": plan.CodeSHA, "ledger_written": in.Budget.LedgerPath != ""})
}

func answerRun(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := newFset("answer run", []string{"root", "split", "freeze-sha", "run", "profile", "reserve", "ledger"}, map[string]int{"concurrency": 0}, []string{"allow-hosted", "quiet"})
	if err := f.parse(args, "root", "split", "freeze-sha", "run", "profile"); err != nil {
		return err
	}
	pb, err := readLimited(f.s("profile"), maxSettingsBytes, "profile settings")
	if err != nil {
		return err
	}
	var reserve []byte
	if f.s("reserve") != "" {
		if reserve, err = readLimited(f.s("reserve"), maxReserveBytes, "answer reserve"); err != nil {
			return err
		}
	}
	l, err := f.suite(ctx)
	if err != nil {
		return err
	}
	b, err := newAnswerBackend(pb, f.b("allow-hosted"))
	if err != nil {
		return fmt.Errorf("answerer backend: %w", err)
	}
	host, _ := os.Hostname()
	if !f.b("quiet") {
		fmt.Fprintln(stderr, "answer run: dispatching planned tasks through admission")
	}
	rep, err := answer.Run(ctx, f.s("run"), b, answer.RunOptions{Suite: l.Pin, LedgerPath: f.s("ledger"), Questions: l.Questions(), ProfileBytes: pb, Reserve: reserve, CodeSHA: codeSHA(),
		Owner: fmt.Sprintf("%s:%d", host, os.Getpid()), Concurrency: f.i("concurrency")})
	if eerr := emit(stdout, reportJSON(rep)); eerr != nil && err == nil {
		err = eerr
	}
	if err != nil {
		return err
	}
	if n := rep.Failed + rep.ProtocolError + rep.Unknown + rep.Unrun + rep.BudgetBlocked; n > 0 {
		return fmt.Errorf("%d tasks are not accepted", n)
	}
	return nil
}

// ---- judge / o2 ----

type suiteLookup struct {
	l       *suite.Loaded
	support func(question.OpaqueID) ([]string, error)
}

func (s suiteLookup) Gold(id question.OpaqueID) (suite.Gold, bool) { return s.l.Gold(id) }
func (s suiteLookup) Category(id question.OpaqueID) (string, bool) { return s.l.Category(id) }
func (s suiteLookup) SupportText(id question.OpaqueID) ([]string, error) {
	if s.support == nil {
		return nil, errors.New("no support source")
	}
	return s.support(id)
}

func loadKey(path string, create bool) (judge.HMACKey, error) {
	b, err := artifact.ReadFileLimited(path, 4096)
	if err == nil {
		k := strings.TrimSpace(string(b))
		if len(k) < 32 {
			return nil, errors.New("blind key file is too short")
		}
		return judge.HMACKey(k), nil
	}
	if !create {
		return nil, errors.New("blind key file unreadable (use --create-key to create it)")
	}
	var raw [32]byte
	if _, err := crand.Read(raw[:]); err != nil {
		return nil, errors.New("cannot generate a blind key")
	}
	k := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, errors.New("cannot create the key directory")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errors.New("cannot create the blind key file")
	}
	defer f.Close()
	if _, err := f.WriteString(k + "\n"); err != nil || f.Sync() != nil {
		return nil, errors.New("cannot write the blind key file")
	}
	return judge.HMACKey(k), nil
}

type judgeInputs struct {
	plan    judge.JudgePlan
	packets []judge.BlindPacket
	lookup  suiteLookup
	sel     map[string]answer.SelectedAnswer
	ap      answer.AnswerPlan
	key     judge.HMACKey
}

func buildJudge(ctx context.Context, f *fset, create bool) (*judgeInputs, error) {
	l, err := f.suite(ctx)
	if err != nil {
		return nil, err
	}
	jp, err := readLimited(f.s("judge-profile"), maxSettingsBytes, "judge profile")
	if err != nil {
		return nil, err
	}
	// an API judge is planned with its price table: the pricing binding is part of the plan
	var pricing *judge.JudgePricingBinding
	switch {
	case isAnthropicJudge(jp):
		if f.s("price-table") == "" {
			return nil, fmt.Errorf("%s: --price-table is required for an anthropic judge profile (try --help)", f.name)
		}
		pt, err := readLimited(f.s("price-table"), maxReserveBytes, "price table")
		if err != nil {
			return nil, err
		}
		prof, err := profileFromSettings(jp)
		if err != nil {
			return nil, fmt.Errorf("judge profile: %w", err)
		}
		b, err := judge.BindPricing(prof, pt)
		if err != nil {
			return nil, err
		}
		pricing = &b
	case f.s("price-table") != "":
		return nil, fmt.Errorf("%s: --price-table belongs to an anthropic judge profile (try --help)", f.name)
	}
	ap, err := answer.LoadPlan(f.s("run"))
	if err != nil {
		return nil, err
	}
	if ap.Suite != l.Pin { // the opaque ids are positional: only the exact sealed suite may supply gold
		return nil, ident.Fail(ident.CodeIdentityDrift, "suite pin differs from the sealed answer plan")
	}
	key, err := loadKey(f.s("key-file"), create)
	if err != nil {
		return nil, err
	}
	sel, err := answer.Selected(f.s("run"))
	if err != nil {
		return nil, err
	}
	lk := suiteLookup{l: l}
	plan, packets, err := judge.BuildPlan(lk, l.Questions(), sel, ap, judge.DefaultIdentity(jp), key)
	if err != nil {
		return nil, err
	}
	if pricing != nil {
		plan = plan.WithPricing(*pricing)
	}
	return &judgeInputs{plan, packets, lk, sel, ap, key}, nil
}

// publishDir writes files into a new private directory atomically (staged, then renamed).
func publishDir(out string, files map[string][]byte, modes map[string]os.FileMode) error {
	if err := notExists(out); err != nil {
		return err
	}
	parent := filepath.Dir(out)
	if err := os.MkdirAll(parent, artifact.DirMode); err != nil {
		return errors.New("cannot create output directory")
	}
	tmp, err := os.MkdirTemp(parent, ".g3-export-")
	if err != nil {
		return errors.New("cannot create output directory")
	}
	defer os.RemoveAll(tmp)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(tmp, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return errors.New("cannot write output")
		}
		if err := artifact.WriteFileSync(p, files[n]); err != nil {
			return errors.New("cannot write output")
		}
		if err := os.Chmod(p, modes[n]); err != nil {
			return errors.New("cannot write output")
		}
	}
	if err := os.Chmod(tmp, 0o700); err != nil {
		return errors.New("cannot write output")
	}
	if err := os.Rename(tmp, out); err != nil {
		return ident.Fail(ident.CodeExists, filepath.Base(out))
	}
	return artifact.SyncDir(parent)
}

func jsonl(v any, n int, at func(int) any) ([]byte, error) {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		b, err := json.Marshal(at(i))
		if err != nil {
			return nil, err
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	return []byte(sb.String()), nil
}

func cmdJudge(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub, rest, err := subcommand("judge", args, "export-blind", "run", "resume", "status", "synthetic")
	if err != nil {
		return err
	}
	switch sub {
	case "run", "resume":
		return judgeRun(ctx, sub == "resume", rest, stdout, stderr)
	case "status":
		return judgeStatus(rest, stdout)
	case "synthetic":
		return judgeSynthetic(ctx, rest, stdout, stderr)
	}
	f := newFset("judge export-blind", []string{"root", "split", "freeze-sha", "run", "judge-profile", "key-file", "out", "price-table"}, nil, []string{"create-key", "quiet"})
	if err := f.parse(rest, "root", "split", "freeze-sha", "run", "judge-profile", "key-file", "out"); err != nil {
		return err
	}
	if err := notExists(f.s("out")); err != nil {
		return err
	}
	ji, err := buildJudge(ctx, f, f.b("create-key"))
	if err != nil {
		return err
	}
	pk, err := jsonl(nil, len(ji.packets), func(i int) any { return ji.packets[i] })
	if err != nil {
		return err
	}
	pb, err := json.Marshal(ji.plan)
	if err != nil {
		return err
	}
	if !f.b("quiet") {
		fmt.Fprintf(stderr, "judge export-blind: %d blind packets\n", len(ji.packets))
	}
	if err := publishDir(f.s("out"), map[string][]byte{"blind-packets.jsonl": pk, "private/JUDGE-PLAN.json": append(pb, '\n')},
		map[string]os.FileMode{"blind-packets.jsonl": 0o444, "private/JUDGE-PLAN.json": 0o400}); err != nil {
		return err
	}
	return emit(stdout, map[string]any{"packets": len(ji.packets), "judge_id": ji.plan.Judge.ID(), "judge_plan_id": ji.plan.JudgePlanID, "answer_plan_id": ji.plan.AnswerPlanID,
		"seed_commitment": ji.plan.SeedCommitment, "packets_sha256": ident.HashBytes(pk)})
}

// supportFrom resolves the fixed gold support of a question from a closed store copy.
func supportFrom(ctx context.Context, svc *minerva.Service, space string, l *suite.Loaded) func(question.OpaqueID) ([]string, error) {
	reader := model.Auth{Principal: "g3-reader", Spaces: []string{space}}
	inScope := map[string]bool{}
	for _, c := range l.SourceScope().Conversations {
		inScope[c] = true
	}
	return func(id question.OpaqueID) ([]string, error) {
		g, ok := l.Gold(id)
		if !ok {
			return nil, ident.Fail(ident.CodeUsage, "gold")
		}
		var out []string
		for _, grp := range g.SupportGroups {
			var parts []string
			for _, sp := range grp {
				q, err := svc.OpenSpan(ctx, reader, sp.Ref) // the frozen part digest stays: a changed source refuses
				if err != nil || !inScope[q.ConversationID] {
					return nil, ident.Fail(ident.CodeUnreadable, "support span")
				}
				parts = append(parts, q.Text)
			}
			out = append(out, strings.Join(parts, "\n"))
		}
		return out, nil
	}
}

func cmdO2(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	_, rest, err := subcommand("o2", args, "export")
	if err != nil {
		return err
	}
	f := newFset("o2 export", []string{"root", "split", "freeze-sha", "run", "judge-profile", "key-file", "store", "space", "out", "price-table", "policy", "cells"},
		map[string]int{"n": 30, "per-cell": 0, "core-per-cell": 0}, []string{"quiet"})
	if err := f.parse(rest, "root", "split", "freeze-sha", "run", "judge-profile", "key-file", "store", "space", "out"); err != nil {
		return err
	}
	pol, err := o2PolicyOf(f)
	if err != nil {
		return err
	}
	if err := notExists(f.s("out")); err != nil {
		return err
	}
	ji, err := buildJudge(ctx, f, false)
	if err != nil {
		return err
	}
	l, err := f.suite(ctx)
	if err != nil {
		return err
	}
	svc, err := minerva.Open(ctx, f.s("store"))
	if err != nil {
		return errors.New("store unreadable")
	}
	defer svc.Close()
	ji.lookup.support = supportFrom(ctx, svc, f.s("space"), l)
	task := map[string]answer.PlanTask{}
	for _, t := range ji.ap.Tasks {
		task[t.TaskID] = t
	}
	meta := map[string]judge.StratumMeta{}
	for _, lk := range ji.plan.Links {
		t := task[lk.TaskID]
		cat, _ := ji.lookup.Category(t.Question)
		g, _ := ji.lookup.Gold(t.Question)
		out := ji.sel[lk.TaskID].Output
		meta[lk.BlindID] = stratumOf(lk.Cell, cat, g.Answerability, out)
	}
	sealed, err := judge.SelectO2(ji.plan, meta, pol, ji.key)
	if err != nil {
		return err
	}
	o2, err := judge.BuildO2(sealed, ji.lookup, ji.packets)
	if err != nil {
		return err
	}
	pk, err := jsonl(nil, len(o2), func(i int) any { return o2[i] })
	if err != nil {
		return err
	}
	pb, _ := json.Marshal(sealed)
	mb, _ := json.Marshal(sealed.O2)
	if err := publishDir(f.s("out"), map[string][]byte{"o2-packets.jsonl": pk, "private/JUDGE-PLAN.json": append(pb, '\n'), "private/O2-SAMPLE.json": append(mb, '\n')},
		map[string]os.FileMode{"o2-packets.jsonl": 0o444, "private/JUDGE-PLAN.json": 0o400, "private/O2-SAMPLE.json": 0o400}); err != nil {
		return err
	}
	res := map[string]any{"packets": len(o2), "requested": sealed.O2.Requested, "available": sealed.O2.Available, "sample_id": sealed.O2.SampleID,
		"judge_plan_id": sealed.JudgePlanID, "seed_commitment": sealed.SeedCommitment, "packets_sha256": ident.HashBytes(pk)}
	if sealed.O2.PolicyVersion == 2 {
		core, short, coreShort := 0, 0, 0
		for _, q := range sealed.O2.Cells {
			core, short, coreShort = core+q.SelectedCore, short+q.Shortage, coreShort+q.CoreShortfall()
		}
		res["policy_version"], res["core_selected"], res["core_target"], res["shortage"], res["core_shortfall"] = 2, core, sealed.O2.CoreTarget, short, coreShort
	}
	return emit(stdout, res)
}

// o2PolicyOf validates the policy flags of o2 export: v1 (the default, --n) or cell-quota.
func o2PolicyOf(f *fset) (judge.O2Policy, error) {
	switch f.s("policy") {
	case "", "v1":
		if f.set("per-cell") || f.set("core-per-cell") || f.s("cells") != "" {
			return judge.O2Policy{}, errors.New("o2 export: --per-cell, --core-per-cell and --cells belong to --policy cell-quota (try --help)")
		}
		return judge.O2Policy{N: f.i("n")}, nil
	case "cell-quota":
		if f.set("n") {
			return judge.O2Policy{}, errors.New("o2 export: --n belongs to --policy v1; cell-quota derives N from --per-cell (try --help)")
		}
		if f.i("per-cell") < 1 {
			return judge.O2Policy{}, errors.New("o2 export: --per-cell is required (a positive number) for --policy cell-quota (try --help)")
		}
		if !f.set("core-per-cell") {
			return judge.O2Policy{}, errors.New("o2 export: --core-per-cell is required for --policy cell-quota (try --help)")
		}
		if f.i("core-per-cell") < 0 || f.i("core-per-cell") > f.i("per-cell") {
			return judge.O2Policy{}, errors.New("o2 export: --core-per-cell must be between 0 and --per-cell (try --help)")
		}
		var cells []string
		if f.s("cells") == "" {
			for _, c := range store.CalCells() {
				cells = append(cells, answer.CellName(c))
			}
		} else {
			cells = strings.Split(f.s("cells"), ",")
		}
		known := map[string]bool{}
		for _, c := range store.CalCells() {
			known[answer.CellName(c)] = true
		}
		for _, c := range cells {
			if !known[c] {
				return judge.O2Policy{}, fmt.Errorf("o2 export: unknown cell %q in --cells (try --help)", c)
			}
		}
		return judge.O2Policy{Version: 2, Cells: cells, PerCell: f.i("per-cell"), Core: f.i("core-per-cell")}, nil
	}
	return judge.O2Policy{}, fmt.Errorf("o2 export: unknown --policy %q (v1 or cell-quota; try --help)", f.s("policy"))
}

// stratumOf is the metadata-only stratum of one selected answer: cell, category, answerability and
// the two structural flags (abstained, and non-blank answer text). Calibration and o2 export use it.
func stratumOf(cell, category, answerability string, out answer.Output) judge.StratumMeta {
	return judge.StratumMeta{Cell: cell, Category: category, Answerability: answerability, Abstained: out.Abstained, Empty: strings.TrimSpace(out.Answer) == ""}
}
