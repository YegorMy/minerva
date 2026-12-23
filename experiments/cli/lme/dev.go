package lme

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/YegorMy/minerva/experiments/longmemeval/devrun"
)

const usageDev = `minerva-lab lme dev --config FILE [--dry-run] [--allow-hosted] [--quiet]

Run the M4b development pipeline: persistent per-case import, P2 Luna extraction,
local evidence/belief indexes, static raw and c20_evraw (49152 bytes), blinded LME
requests, metered Anthropic judge, aggregate JSON report. With ParentConfig, run
only agent-raw/drill on the completed parent's stores and report all four cells.

--config FILE   explicit benchmark, exposure, profiles, prompt, price tables, run
                directory, FinancialProtocol:"rundb-local-budget/1" and separate
                P2/raw/hybrid/judge USD caps.
                Agent follow-up: ParentConfig, new RunDir, FinancialProtocol,
                AgentRawMaxUSD, AgentDrillMaxUSD and JudgeMaxUSD; other inputs
                are inherited from the completed parent.
                Optional StaticJudgeReport points to its corrected 2-cell report.
                Judge-only recovery: ParentConfig, new RunDir, JudgeOnly:true
                and JudgeMaxUSD; reads saved finals and runs only new judgments.
--dry-run       counts and heuristic stage estimates, reserve upper bounds, each
                stage cap, and an illustrative four-cell eval
                projection. Reads inputs only: no database/file writes, key lookup,
                model call, embedding or reranking. Estimates are not measured costs.
--allow-hosted  required for execution: source text, questions and final answers go
                to the configured APIs; only the blinded judge receives gold.
--quiet         suppress count-only progress on stderr (JSON stdout is unchanged).

Default sample: 40 stratified cases from exposure.pilot_cases only, seed
lme-m4b-dev/1. exposure.case_ids is the historical union excluded from evaluation;
default eval size is 500 minus that union (53 exposed gives 447). Every phase
has an independent local cap before paid work; there is no global cross-store cap.
Retired funding configs/run directories require their pinned legacy binary.
P2Concurrency in the config defaults to 8 independent stores (range 1-8); P2
stays sequential inside each store, and local indexes are built sequentially.
Agent limits: 6 decisions including final, 16384 bytes/result, 49152 bytes total
including matched bootstrap and repeat deliveries; 1 technical retry/decision.
Follow-up does not repeat P2, static answers or their judgments. It uses new
scopes/caps; inherited money appears once. A separate owner GO is needed to run it.
Judge-only recovery replaces prior judgment scores/reasons in its new report;
answer tokens/money and P2 remain inherited. It constructs only the judge adapter.

Restart with the same config/run directory; completed calls replay from journals.
Unknown money stays reserved. Existing stores are never replaced. Output reports
correct/full planned denominator, non-final reasons, answer tokens/correct (null
when unavailable), P2 coverage holes, settled money and unknown/open reserves.
Haiku-judged LME is not an official LongMemEval score.

Config fields and a runnable setup example: experiments/longmemeval/devrun/README.md.
Examples:
  minerva-lab lme dev --config m4b-dev.json --dry-run
  minerva-lab lme dev --config m4b-dev.json --allow-hosted --quiet
  minerva-lab lme dev --config m4b-agents.json --dry-run
  minerva-lab lme dev --config m4b-judge-recovery.json --dry-run
`

func runDev(ctx context.Context, args []string, out, errOut io.Writer) error {
	for _, a := range args {
		if isHelp(a) {
			_, err := io.WriteString(out, usageDev)
			return err
		}
	}
	fs := flag.NewFlagSet("dev", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	config := fs.String("config", "", "")
	dry := fs.Bool("dry-run", false, "")
	hosted := fs.Bool("allow-hosted", false, "")
	quiet := fs.Bool("quiet", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *config == "" {
		return errors.New("dev: --config FILE required; run minerva-lab lme dev --help")
	}
	if !*dry && !*hosted {
		return errors.New("dev: execution requires --allow-hosted; use --dry-run for an offline estimate")
	}
	p, err := devrun.Load(*config)
	if err != nil {
		return err
	}
	if *dry {
		e, err := p.Estimate()
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(e)
	}
	a, err := p.Adapters(*hosted)
	if err != nil {
		return err
	}
	var progress func(string, int)
	if !*quiet {
		progress = func(stage string, n int) { fmt.Fprintf(errOut, "lme dev: %s completed=%d\n", stage, n) }
	}
	rep, err := p.Run(ctx, a, progress)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(rep)
}
