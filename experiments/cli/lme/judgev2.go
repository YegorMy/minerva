package lme

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/experiments/longmemeval/pilotrun"
)

const usageJudgeV2 = `Judge v2 commands (LME judge v2 rescore of the finished pilot, RFC-013). They never touch the parent
run: its journals, report and ledger entries are only read. Output is counts and hashes only.

  minerva-lab lme judge-v2 snapshot  --config FILE --parent DIR --root DIR
      Offline, no model call. Builds the parent snapshot (every scheduled key once: accepted
      answers eligible, the rest explicit unrun; parent manifest and report pins, answer-journal
      hashes, accepted task/attempt linkage, question/gold/hypothesis hashes) and the v2 manifest
      (pinned to the running binary) and writes manifest, snapshot and input record into the new
      root. Refuses a root bound to a different manifest, snapshot or input. --config is the pilot
      run config; --parent must be its run_root.
  minerva-lab lme judge-v2 preflight --root DIR
      Offline, no model call. Verifies manifest, snapshot against the parent evidence, identity of
      prompts/template/schema/parser, judge profile and subscription backend, ledger and caps, root
      separation and the running binary; prints the summary and writes the preflight receipt.
  minerva-lab lme judge-v2 run       --root DIR [--resume]
      LIVE: judge calls through the parent's pinned Haiku subscription lane (stage "judge-v2" in
      the single LME ledger, at most 300 calls, concurrency 2, at most 3 attempts per task).
      Refuses without a matching preflight receipt and re-runs the full preflight first. A root
      that already holds a v2 journal requires --resume.
  minerva-lab lme judge-v2 report    --root DIR
      Offline, needs no credentials and stays available after the call cap is reached. Validates
      the stored manifest, snapshot, parent report/baseline pins, ledger and journal tasks first,
      then writes DIR/report/report.json and report.md from the journals: denominator 250, old
      vs new per cell and overall, both flip directions, old failures separately, unparsed/failed
      and the accounting of both phases.
`

func isJudgeV2Command(c string) bool { return c == "judge-v2" }

// Seams for tests.
var (
	// Offline commands load the pinned evidence only: no backend, no key, no created file.
	loadV2Env       = func(cfg string) (*pilotrun.Env, error) { return pilotrun.LoadEnvOffline(cfg) }
	attachV2Backend = func(v *pilotrun.JudgeV2) error { return v.AttachBackend() }
	runningBuild    = pilotrun.BuildPinOfExecutable
)

func runJudgeV2Command(ctx context.Context, args []string, out io.Writer) error {
	for _, a := range args[1:] {
		if a == "-h" || a == "--help" || a == "-help" {
			_, err := io.WriteString(out, usageJudgeV2)
			return err
		}
	}
	if len(args) < 2 {
		return errUsage
	}
	sub := args[1]
	fs := flag.NewFlagSet("judge-v2 "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg, parent, root := fs.String("config", "", ""), fs.String("parent", "", ""), fs.String("root", "", "")
	resume := fs.Bool("resume", false, "")
	switch sub {
	case "snapshot", "preflight", "run", "report":
	default:
		return errUsage
	}
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 || *root == "" {
		return errUsage
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	allowed := map[string][]string{"snapshot": {"config", "parent", "root"}, "preflight": {"root"}, "run": {"root", "resume"}, "report": {"root"}}[sub]
	for n := range set {
		ok := false
		for _, a := range allowed {
			ok = ok || a == n
		}
		if !ok {
			return errUsage
		}
	}
	if sub == "snapshot" {
		if *cfg == "" || *parent == "" {
			return errUsage
		}
		return cmdV2Snapshot(*cfg, *parent, *root, out)
	}
	v, err := openV2(*root)
	if err != nil {
		return err
	}
	switch sub {
	case "preflight":
		s, err := v.PreflightFull(mustBuild())
		if err != nil {
			return err
		}
		if err := v.WriteReceipt(s); err != nil {
			return err
		}
		printSummary(out, s, "preflight ok")
		return nil
	case "run":
		return cmdV2Run(ctx, v, *resume, out)
	default:
		return cmdV2Report(v, out)
	}
}

func mustBuild() pilot.BuildPin {
	b, err := runningBuild()
	if err != nil {
		return pilot.BuildPin{Dirty: true}
	}
	return b
}

func canon(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(a); err == nil {
		return r
	}
	return a
}

func cmdV2Snapshot(cfg, parent, root string, out io.Writer) error {
	cfgAbs, err := filepath.Abs(cfg)
	if err != nil {
		return err
	}
	cb, err := os.ReadFile(cfgAbs)
	if err != nil {
		return err
	}
	e, err := loadV2Env(cfgAbs)
	if err != nil {
		return err
	}
	if canon(e.RunRoot) != canon(parent) {
		return fmt.Errorf("--parent is not the run_root of --config")
	}
	build, err := runningBuild()
	if err != nil {
		return err
	}
	v, err := e.NewJudgeV2(root, build)
	if err != nil {
		return err
	}
	if err := v.M.ValidatePilot(); err != nil {
		return err
	}
	if err := v.WriteRoot(pilotrun.V2Input{Config: cfgAbs, ConfigSHA256: pilotSHA(cb), ParentRoot: canon(e.RunRoot)}); err != nil {
		return err
	}
	msha, _ := v.M.SHA256()
	ssha, _ := v.Snap.SHA256()
	fmt.Fprintf(out, "judge-v2 snapshot written: keys %d eligible %d unrun %d manifest_sha256 %s snapshot_sha256 %s identity_sha256 %s parent_manifest_sha256 %s parent_report_sha256 %s\n",
		len(v.Snap.Entries), v.Snap.Eligible(), len(v.Snap.Entries)-v.Snap.Eligible(), msha, ssha, v.M.IdentitySHA256, v.M.ParentManifestSHA256, v.M.ParentReportSHA256)
	return nil
}

// openV2 loads the parent environment named by the root's input record and the stored v2 files.
func openV2(root string) (*pilotrun.JudgeV2, error) {
	in, err := pilotrun.ReadV2Input(root)
	if err != nil {
		return nil, fmt.Errorf("judge v2 root (run snapshot first): %w", err)
	}
	cb, err := os.ReadFile(in.Config)
	if err != nil {
		return nil, err
	}
	if pilotSHA(cb) != in.ConfigSHA256 {
		return nil, fmt.Errorf("the pilot run config changed since the snapshot")
	}
	e, err := loadV2Env(in.Config)
	if err != nil {
		return nil, err
	}
	if canon(e.RunRoot) != in.ParentRoot {
		return nil, fmt.Errorf("the config run_root differs from the one recorded in the root")
	}
	return pilotrun.LoadJudgeV2(e, root)
}

func printSummary(out io.Writer, s pilotrun.V2Summary, head string) {
	fmt.Fprintf(out, "%s: keys %d eligible %d unrun %d old_failed %d\n", head, s.Scheduled, s.Eligible, s.Unrun, s.OldFailed)
	fmt.Fprintf(out, "  manifest_sha256 %s\n  snapshot_sha256 %s\n  identity_sha256 %s\n  parent_manifest_sha256 %s\n  parent_report_sha256 %s\n",
		s.ManifestSHA, s.SnapshotSHA, s.IdentitySHA, s.ParentManifestSHA, s.ParentReportSHA)
	fmt.Fprintf(out, "  stage %s (parent stage %s, parent calls %d, v2 calls so far %d) profile %s model %s\n  call_cap %d concurrency %d max_attempts %d\n",
		s.Stage, s.ParentStage, s.ParentCalls, s.V2CallsSoFar, s.Profile, s.Model, s.MaxCalls, s.Concurrency, s.MaxAttempts)
}

func cmdV2Run(ctx context.Context, v *pilotrun.JudgeV2, resume bool, out io.Writer) error {
	// only the verified judge backend is built; Preflight binds it to the pinned judge profile
	if err := attachV2Backend(v); err != nil {
		return err
	}
	s, err := v.PreflightFull(mustBuild())
	if err != nil {
		return err
	}
	if err := v.RequireReceipt(s); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(v.Root, "judge-v2")); err == nil && !resume {
		return fmt.Errorf("the root already holds a v2 journal; pass --resume to continue it")
	}
	printSummary(out, s, "starting judge-v2 run")
	rep, err := v.Run(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "judge-v2 run finished: %+v\n", rep)
	return cmdV2Report(v, out)
}

func cmdV2Report(v *pilotrun.JudgeV2, out io.Writer) error {
	r, err := v.BuildReport()
	if err != nil {
		return err
	}
	dir := filepath.Join(v.Root, "report")
	if err := writeV2Report(dir, r); err != nil {
		return err
	}
	fmt.Fprintf(out, "judge-v2 report %s: denominator %d eligible %d old correct %d/%d new correct %d/%d yes_to_no %d no_to_yes %d old_failures %d new_failures %d v2_calls %d (parent %d)\n",
		dir, r.Denominator, r.Eligible, r.Old.Correct, r.Old.Scheduled, r.New.Correct, r.New.Scheduled, len(r.YesToNo), len(r.NoToYes),
		len(r.OldFailures), len(r.NewFailures), r.Accounting.V2Calls, r.Accounting.ParentCalls)
	return nil
}

func writeV2Report(dir string, r *pilotrun.V2Report) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), b, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(v2Markdown(r)), 0o644)
}

func pctBlock(b pilotrun.Block) string {
	p := "n/a"
	if b.CorrectOverParsed != nil {
		p = fmt.Sprintf("%.1f%%", 100**b.CorrectOverParsed)
	}
	return fmt.Sprintf("%d/%d (%.1f%% of scheduled, %s of parsed) parsed %d unparsed %d failed %d unknown %d unrun %d stopped %d missing %d",
		b.Correct, b.Scheduled, 100*b.CorrectOverScheduled, p, b.Parsed, b.Unparsed, b.Failed, b.Unknown, b.Unrun, b.Stopped, b.Missing)
}

func v2Markdown(r *pilotrun.V2Report) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Judge v2 rescore (%s)\n\n%s\n\nDenominator %d scheduled keys, %d eligible (accepted answers). Manifest %s, snapshot %s.\n\n", r.Label, r.Exploratory, r.Denominator, r.Eligible, r.ManifestSHA256, r.SnapshotSHA256)
	fmt.Fprintf(&s, "## Overall\n\n- old: %s\n- new: %s\n\n## Per cell\n\n", pctBlock(r.Old), pctBlock(r.New))
	for _, c := range r.Cells {
		fmt.Fprintf(&s, "### %s / %s\n\n- old: %s\n- new: %s\n\n", c.Cell.Representation, c.Cell.ExtractorProfile, pctBlock(c.Old), pctBlock(c.New))
	}
	fmt.Fprintf(&s, "## Transitions (eligible keys, old to new)\n\n")
	olds := make([]string, 0, len(r.Transitions))
	for o := range r.Transitions {
		olds = append(olds, o)
	}
	sort.Strings(olds)
	for _, o := range olds {
		news := make([]string, 0)
		for n := range r.Transitions[o] {
			news = append(news, n)
		}
		sort.Strings(news)
		for _, n := range news {
			fmt.Fprintf(&s, "- %s -> %s: %d\n", o, n, r.Transitions[o][n])
		}
	}
	fmt.Fprintf(&s, "\nyes to no: %d\nno to yes: %d\n\n", len(r.YesToNo), len(r.NoToYes))
	fmt.Fprintf(&s, "## Old judge failures (not part of the flip counts): %d\n\n", len(r.OldFailures))
	for _, row := range r.OldFailures {
		fmt.Fprintf(&s, "- %s: old %s, new %s\n", row.Key, row.Old, row.New)
	}
	fmt.Fprintf(&s, "\n## New judge failures (unparsed/failed/unknown/stopped/missing): %d\n\n", len(r.NewFailures))
	for _, row := range r.NewFailures {
		fmt.Fprintf(&s, "- %s: old %s, new %s (attempts %d)\n", row.Key, row.Old, row.New, row.NewAttempts)
	}
	if len(r.DiagnosticCounts) > 0 {
		fmt.Fprintf(&s, "\n## Explanation diagnostics\n\n")
		ds := make([]string, 0)
		for d := range r.DiagnosticCounts {
			ds = append(ds, d)
		}
		sort.Strings(ds)
		for _, d := range ds {
			fmt.Fprintf(&s, "- %s: %d\n", d, r.DiagnosticCounts[d])
		}
	}
	a := r.Accounting
	fmt.Fprintf(&s, "\n## Accounting (both phases, single LME ledger)\n\n- parent stage %q judge calls: %d\n- v2 stage %q judge calls: %d (cap %d, journal attempts %d, unknown-token calls %d)\n- total judge calls: %d\n- subscription USD: %s\n",
		a.ParentStage, a.ParentCalls, a.V2Stage, a.V2Calls, a.V2CallCap, a.V2JournalCalls, a.V2TokenUnknown, a.TotalJudgeCalls, a.SubscriptionUSD)
	return s.String()
}
