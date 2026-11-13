package lme

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/experiments/longmemeval/pilotrun"
)

const usagePilot = `Pilot commands (LongMemEval pilot, PILOT-DESIGN.md). Model-bearing commands call models only
through the pinned runner settings, verify the binary sha256 and clean VCS revision against the
manifest build pin, and take no key value (backends read their key variable by name).

  minerva-lab lme pilot-manifest --inputs FILE --out FILE
      Build and validate lme-pilot/1 from pins (no model call); writes FILE and FILE.sha256.
  minerva-lab lme pilot-validate --manifest FILE
      Validate a manifest offline.
  minerva-lab lme dev-check  --config FILE
      Framed dev check on the single dev case: 232 extraction tasks, 5 answers, 5 judge tasks.
      Writes <run_root>/devcheck/measurements.jsonl; prints counts only, no verdicts.
  minerva-lab lme pilot-run  --config FILE
      Launch/resume the pilot: raw, then the two extractor lanes in parallel (A then B), answers,
      Haiku judge, then report. Safe to re-run: every stage resumes from its journal.
  minerva-lab lme pilot-report --config FILE [--dev]
      Rebuild report.json and report.md from the journals (no model call, no build check).

The --config file is lme-pilot-run config (paths only): manifest, public_root, private_map, run_root,
ledger_path, profile_settings{profile id: settings path}, embedding_settings, reranker_settings,
allow_hosted, optional blind_seed.
`

func isPilotCommand(c string) bool {
	switch c {
	case "pilot-manifest", "pilot-validate", "dev-check", "pilot-run", "pilot-report":
		return true
	}
	return false
}

func runPilotCommand(ctx context.Context, args []string, out io.Writer) error {
	for _, a := range args[1:] {
		if a == "-h" || a == "--help" || a == "-help" {
			_, err := io.WriteString(out, usagePilot)
			return err
		}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	inputs, outp, manifest := fs.String("inputs", "", ""), fs.String("out", "", ""), fs.String("manifest", "", "")
	cfg, dev := fs.String("config", "", ""), fs.Bool("dev", false, "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return errUsage
	}
	switch args[0] {
	case "pilot-manifest":
		if *inputs == "" || *outp == "" {
			return errUsage
		}
		m, err := pilotrun.BuildManifest(*inputs)
		if err != nil {
			return err
		}
		b, err := pilotrun.MarshalManifest(m)
		if err != nil {
			return err
		}
		if err := writeNew(*outp, b); err != nil {
			return err
		}
		sum := pilotSHA(b)
		if err := writeNew(*outp+".sha256", []byte(sum+"\n")); err != nil {
			return err
		}
		fmt.Fprintf(out, "manifest %s sha256 %s cases %d cells %d spent_before_nano_usd %d\n", *outp, sum, len(m.PilotCases), len(m.Cells), m.Budget.SpentBefore)
		return nil
	case "pilot-validate":
		if *manifest == "" {
			return errUsage
		}
		m, sum, err := pilotrun.LoadManifest(*manifest)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "manifest valid sha256 %s cases %d cells %d\n", sum, len(m.PilotCases), len(m.Cells))
		return nil
	}
	if *cfg == "" {
		return errUsage
	}
	switch args[0] {
	case "dev-check":
		return cmdDevCheck(ctx, *cfg, out)
	case "pilot-run":
		return cmdPilotRun(ctx, *cfg, out)
	default:
		e, err := pilotrun.LoadEnv(*cfg, *dev, false)
		if err != nil {
			return err
		}
		return writeAndPrintReport(e, out)
	}
}

func cmdDevCheck(ctx context.Context, cfg string, out io.Writer) error {
	e, err := pilotrun.LoadEnv(cfg, true, true)
	if err != nil {
		return err
	}
	lanes := e.M.Order.Lanes
	plan := pilot.NewDevCheckPlan(e.M.FramingSHA256, lanes[0].ExtractorProfile, lanes[1].ExtractorProfile)
	if err := plan.Validate(); err != nil {
		return err
	}
	if err := e.Launch(ctx, pilotrun.LaunchOptions{}); err != nil {
		return err
	}
	n, err := e.WriteDevMeasurements(filepath.Join(e.RunRoot, "devcheck"))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "dev check: %d measurement records in %s (plan: %d extraction tasks, %d answers, %d judge tasks, judge call cap %d)\n",
		n, filepath.Join(e.RunRoot, "devcheck", "measurements.jsonl"), plan.ExtractionTasks, plan.AnswerTasks, plan.JudgeTasks, plan.JudgeMaxCalls)
	return nil
}

func cmdPilotRun(ctx context.Context, cfg string, out io.Writer) error {
	e, err := pilotrun.LoadEnv(cfg, false, true)
	if err != nil {
		return err
	}
	if err := e.Launch(ctx, pilotrun.LaunchOptions{}); err != nil {
		return err
	}
	return writeAndPrintReport(e, out)
}

func writeAndPrintReport(e *pilotrun.Env, out io.Writer) error {
	r, err := e.BuildReport()
	if err != nil {
		return err
	}
	dir := filepath.Join(e.RunRoot, "report")
	if e.Dev {
		// Dev check is measurement only: no quality statement is written or printed.
		return nil
	}
	if err := pilotrun.WriteReport(dir, r); err != nil {
		return err
	}
	o := r.Overall
	fmt.Fprintf(out, "report %s: %s correct %d/%d scheduled (parsed %d, unparsed %d, failed %d, unknown %d, unrun %d, stopped %d, missing %d)\n",
		dir, pilot.JudgeLabel, o.Correct, o.Scheduled, o.Parsed, o.Unparsed, o.Failed, o.Unknown, o.Unrun, o.Stopped, o.Missing)
	return nil
}

func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func pilotSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
