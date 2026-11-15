package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "owner-gists: phase failed; inspect pinned inputs and metadata report (no automatic release/retry)")
		os.Exit(1)
	}
}
func execute(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("minerva-owner-gists", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	phase := f.String("phase", "prepare", "prepare, prepare-pilot, diagnose, run, settle or index")
	parentRun := f.String("from-run", "", "completed original run directory (prepare-pilot only; offline, at most20 invalid groups, cap$0.10)")
	data := f.String("data", "", "copy named store-b (prepare or prepare-pilot; pilot requires a separate temporary copy)")
	runDir := f.String("run-dir", "", "one stable run directory (required)")
	job := f.String("p2-job", "", "P2 full-job.json (prepare)")
	rp := f.String("runner-config", "", "pinned Luna high runner JSON (prepare)")
	price := f.String("price-table", "", "pinned Luna price JSON (prepare)")
	ledger := f.String("lme-ledger", "", "existing lme-openai ledger, ceiling $60 (prepare)")
	hosted := f.Bool("allow-hosted", false, "explicit opt-in for paid run, pinned plan cap; sends source and facts to Luna")
	embedding := f.String("embedding-config", "", "loopback bge-m3 profile for index phase")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, "Usage: minerva-owner-gists --phase prepare --data store-b --run-dir NEW --p2-job FILE --runner-config FILE --price-table FILE --lme-ledger FILE\n       minerva-owner-gists --run-dir DIR --phase run --allow-hosted\n       minerva-owner-gists --run-dir DIR --phase settle\n       minerva-owner-gists --run-dir DIR --phase index --embedding-config FILE\n\nOwner version B only. prepare-pilot --from-run OLD --data TEMP/store-b --run-dir NEW selects up to20 original invalid groups, alternating1/2/3 windows; new allocation cap$0.10 on a separate temporary copy of A, no automatic calls. Fresh full B plans use cap$1.5. diagnose revalidates saved replies with the current quote resolver and checks original canonical spans read-only, without calls/allocation/writes. New plans pin short-quote instructions and gist-quote/2: exact first, then unique whitespace/markdown/typography/casefold matching with original byte offsets; no cross-alias or paraphrase matching. It preserves schema-valid rejected payloads and fixed reason codes for diagnosis.\nprepare is offline: 2–3 adjacent P2 windows per conversation (one for singleton conversations), source input <=64KiB, 32 supplied facts, pinned inputs in private PLAN.json. It does not allocate or call a model. The directory must be new. run requires --allow-hosted and one pinned-cap lme-openai allocation ($1.5 fresh B, $0.10 diagnostic pilot; legacy plans keep $2) under the existing $60 ceiling; no unknown resends, one attempt/group. Canonical notes use inferred basis, exact premises and source evidence; replay is idempotent. No A writes. settle is explicit and preserves unknown/open reserves; index rebuilds all B beliefs, including notes, using loopback only. Mixed belief index is not gist-first.\nOutput: JSON metadata/counts/money, no source/gist text. PLAN.json and run.db contain private inputs/results, mode0600/dir0700. Cancellation joins model calls before return. --help/-h are side-effect-free; errors nonzero, never prompt/provider/source text.\nExample: minerva-owner-gists --run-dir ./gists --phase run --allow-hosted")
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	} else if err != nil || f.NArg() != 0 {
		return errors.New("invalid arguments")
	}
	if *runDir == "" {
		return errors.New("--run-dir required")
	}
	var err error
	*runDir, err = filepath.Abs(*runDir)
	if err != nil {
		return err
	}
	if *phase == "prepare" {
		for _, s := range []*string{data, job, rp, price, ledger} {
			if *s == "" {
				return errors.New("missing prepare path")
			}
			*s, err = filepath.Abs(*s)
			if err != nil {
				return err
			}
		}
		p, err := prepare(ctx, *data, *runDir, *job, *rp, *price, *ledger)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(p.estimate())
	}
	if *phase == "prepare-pilot" {
		if *parentRun == "" || *data == "" {
			return errors.New("--from-run and temporary --data required")
		}
		*data, err = filepath.Abs(*data)
		if err != nil {
			return err
		}
		*parentRun, err = filepath.Abs(*parentRun)
		if err != nil {
			return err
		}
		p, e := preparePilot(ctx, *parentRun, *runDir, *data)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(p.estimate())
	}
	p, err := loadPlan(*runDir)
	if err != nil {
		return err
	}
	switch *phase {
	case "diagnose":
		rep, e := p.diagnose(ctx, *runDir)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(rep)
	case "run":
		if !*hosted {
			return errors.New("paid run requires --allow-hosted")
		}
		backend, err := liveBackend(p)
		if err != nil {
			return err
		}
		rep, err := p.run(ctx, *runDir, backend)
		if rep.States != nil {
			if e := json.NewEncoder(out).Encode(struct {
				PlanID                     any
				Planned, Accepted, Written int
				States                     any
				ErrorCodes                 any
				Money                      any
			}{rep.PlanID, rep.Planned, rep.Accepted, rep.Written, rep.States, rep.ErrorCodes, rep.Money}); e != nil {
				return e
			}
		}
		return err
	case "settle":
		result, err := p.settle(ctx, *runDir)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(result)
	case "index":
		if *embedding == "" {
			return errors.New("--embedding-config required")
		}
		result, err := p.index(ctx, *embedding)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(result)
	default:
		return errors.New("unsupported phase")
	}
}
