// One-off funding bridge for the big-memory import. It makes no model calls: it allocates a
// stage cap from the big-memory ($100) rundb ledger before a paid run and, afterwards, settles
// the stage's spend (read from the product store ledger) into that ledger once.
package ownerfunding

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
)

const help = `Usage: minerva-lab owner funding --phase allocate|settle|status --data STORE --space NAME --stage NAME --ledger FILE --run-dir DIR [--cap-usd X]

One-off bridge between a Minerva product store and the big-memory rundb funding ($100 total, OpenAI).
It makes no model calls and no network calls.

  --phase allocate  Create (idempotently) one allocation for the stage with cap --cap-usd (decimal USD,
                    at most 12 fractional digits) in the big-memory ledger, and write run.db in --run-dir.
                    The product-ledger aggregate (whole space by default) is recorded in run.db as the stage
                    baseline. Refused if the cap does not fit under $100 minus what is already allocated or
                    settled. Repeating the same call is a no-op; another cap for the same stage is an error.
                    Prints JSON: allocation_id, cap_usd, funding_remaining_usd.
  --phase settle    Open the store (recovers expired intents; refused while a writer holds it), compute the
                    spend of this stage = product ledger aggregate now minus the baseline, save
                    SETTLEMENT.json (0600) and settle it into the ledger once. Known spend plus unknown and
                    open reserves stay charged; only the unused cap is released. Repeating is a no-op.
                    Prints JSON money counts (pico dollars).
  --phase status    Read-only: funding remaining, allocation, spend so far, whether a settlement is saved.

Flags:
  --data      Minerva store directory (required)
  --space     space name in that store (required)
  --stage     stage name, e.g. pilot, full (required)
  --ledger    absolute clean path of the big-memory ledger.jsonl (required)
  --run-dir   directory for run.db and SETTLEMENT.json, one per stage (required)
  --cap-usd   stage cap in USD (allocate only)
  --product-ledger  Count only this product ledger (default: whole space). Frozen at allocation.
                    Allocate requires zero exposure on that ledger.
                    A legacy allocation may select a ledger at settlement only with a zero baseline.
                    A frozen scoped ledger may be absent (zero spend, including rollback before any job).

Whole-space stages run sequentially. Concurrent stages must select disjoint product ledgers;
stop old whole-space settlement commands before starting them. JSON and files hold ids and counts only.
--help/-h are side-effect-free. Errors exit nonzero.

Example: minerva-lab owner funding --phase allocate --data ./store --space owner --stage pilot --cap-usd 5 --ledger /abs/big-memory/ledger.jsonl --run-dir ./pilot-funding`

// The product ledger carries the calls; the funding ledger only needs a positive calls cap.
const callsCap = 1

var auth = model.Auth{Principal: "local-owner", Owner: true, Writable: true}

// spend is a product-ledger aggregate (or a delta of two): the money that stays charged.
type spend struct {
	SettledPico        int64 `json:"settled_pico"`
	UnknownReservePico int64 `json:"unknown_reserve_pico"`
	OpenReservePico    int64 `json:"open_reserve_pico"`
}

func totalsSpend(t model.LedgerTotals) spend {
	return spend{t.MeteredPicoUSD, t.UnknownReservedPico, t.OpenReservedPico}
}

func (s spend) minus(b spend) spend {
	return spend{s.SettledPico - b.SettledPico, s.UnknownReservePico - b.UnknownReservePico, s.OpenReservePico - b.OpenReservePico}
}

func (s spend) exposure() rundb.Exposure {
	return rundb.Exposure{SettledPico: s.SettledPico, UnknownReservePico: s.UnknownReservePico, OpenReservePico: s.OpenReservePico}
}

type settlement struct {
	AllocationID  string
	ProductLedger string `json:",omitempty"`
	Baseline      spend
	Current       spend
	Result        rundb.SettleResult
	ReportSHA     string
}

type job struct {
	data, space, stage, runDir string
	productLedger              string
	ledgerBound                bool // selector was frozen in this allocation, rather than a legacy override
	funding                    rundb.Funding
	planID                     ident.SHA256
}

type baseline struct {
	spend
	ProductLedger string `json:"product_ledger,omitempty"`
}

func (j *job) scope() string { return "bigmem:" + j.space + ":" + j.stage }

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if err := execute(context.Background(), args, stdout); err != nil {
		fmt.Fprintln(stderr, "minerva-lab owner funding:", err)
		return 1
	}
	return 0
}

func execute(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("minerva-lab owner funding", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	phase := f.String("phase", "", "")
	data := f.String("data", "", "")
	space := f.String("space", "", "")
	stage := f.String("stage", "", "")
	ledger := f.String("ledger", "", "")
	runDir := f.String("run-dir", "", "")
	capUSD := f.String("cap-usd", "", "")
	productLedger := f.String("product-ledger", "", "")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, help)
		return nil
	} else if err != nil || f.NArg() != 0 {
		return fmt.Errorf("bad invocation (see --help): %w", model.ErrInvalid)
	}
	if *data == "" || *space == "" || *stage == "" || *ledger == "" || *runDir == "" {
		return fmt.Errorf("--data, --space, --stage, --ledger and --run-dir are required: %w", model.ErrInvalid)
	}
	var err error
	if *data, err = filepath.Abs(*data); err != nil {
		return err
	}
	if *runDir, err = filepath.Abs(*runDir); err != nil {
		return err
	}
	j := &job{data: *data, space: *space, stage: *stage, runDir: *runDir,
		productLedger: *productLedger,
		funding:       rundb.Funding{Source: rundb.FundingBigMemory, LedgerPath: *ledger, TotalCapPico: rundb.BigMemoryTotalCapPico}}
	if _, err = j.funding.Resolve(); err != nil {
		return err
	}
	if j.planID, err = ident.HashArray("bigmem-funding/1", j.data, j.space, j.stage); err != nil {
		return err
	}
	var res any
	switch *phase {
	case "allocate":
		c, e := pricetable.DecimalUSDToPico(*capUSD, false)
		if e != nil || c <= 0 {
			return fmt.Errorf("--cap-usd must be a positive decimal: %w", model.ErrInvalid)
		}
		res, err = j.allocate(ctx, c)
	case "settle":
		res, err = j.settle(ctx)
	case "status":
		res, err = j.status(ctx)
	default:
		return fmt.Errorf("--phase must be allocate, settle or status: %w", model.ErrInvalid)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(res)
}

// current is the product-ledger aggregate of the whole space, read without writing.
func (j *job) current(ctx context.Context) (spend, error) {
	ro, err := sqlite.OpenReadOnly(ctx, j.data, nil)
	if err != nil {
		return spend{}, err
	}
	defer ro.Close()
	var t model.LedgerTotals
	if j.productLedger == "" {
		t, err = ro.SpaceLedgerTotals(ctx, auth, j.space)
	} else {
		t, err = ro.LedgerTotalsInSpace(ctx, auth, j.space, j.productLedger)
		if errors.Is(err, model.ErrNotFound) { // allocate may precede the first job on this ledger
			return spend{}, nil
		}
	}
	return totalsSpend(t), err
}

func (j *job) alloc(capPico int64, instance string) (rundb.Allocation, error) {
	root, err := filepath.EvalSymlinks(j.runDir)
	return rundb.Allocation{Scope: j.scope(), Stage: j.stage, CapPico: capPico, CallsCap: callsCap, Funding: j.funding,
		Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "run.db", ParentPlanID: j.planID, InstanceID: instance}}, err
}

func (j *job) remaining() (int64, error) {
	n, err := rundb.CommittedPico(j.funding.LedgerPath)
	return rundb.BigMemoryTotalCapPico - n, err
}

func (j *job) allocate(ctx context.Context, capPico int64) (map[string]any, error) {
	db, err := rundb.Open(j.runDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// The baseline is recorded once, with the run row; a repeat reuses it.
	extra := ""
	if row, e := db.Run(j.scope()); e == nil {
		extra = row.Extra
		var saved baseline
		if json.Unmarshal([]byte(extra), &saved) != nil || (j.productLedger != "" && j.productLedger != saved.ProductLedger) {
			return nil, model.ErrConflict
		}
		j.productLedger = saved.ProductLedger
	} else {
		left, e := j.remaining()
		if e != nil {
			return nil, e
		}
		if capPico > left {
			return nil, fmt.Errorf("cap %s USD exceeds the %s USD left in big-memory: %w", rundb.USD(capPico), rundb.USD(left), model.ErrConflict)
		}
		base, e := j.current(ctx)
		if e != nil {
			return nil, e
		}
		if j.productLedger != "" && base != (spend{}) {
			return nil, fmt.Errorf("allocate a scoped ledger before paid work: %w", model.ErrConflict)
		}
		b, _ := json.Marshal(baseline{spend: base, ProductLedger: j.productLedger})
		extra = string(b)
	}
	a, err := j.alloc(capPico, "")
	if err != nil {
		return nil, err
	}
	row, err := db.EnsureStandaloneRun(rundb.RunSpec{Scope: a.Scope, Kind: a.Stage, PlanSHA: j.planID, AllocationID: a.ID(), StageCapPico: capPico, CallsCap: callsCap,
		Billing: rundb.BillingMetered, MaxAttempts: 1, Extra: extra, Funding: j.funding})
	if err != nil {
		return nil, err
	}
	a.Binding.InstanceID = row.InstanceID
	if _, err = rundb.SealAllocation(a, time.Now()); err != nil {
		return nil, err
	}
	if err = db.BindAllocation(a); err != nil {
		return nil, err
	}
	if err = rundb.VerifyAllocation(j.funding.LedgerPath, a); err != nil {
		return nil, err
	}
	left, err := j.remaining()
	return map[string]any{"allocation_id": a.ID(), "cap_usd": rundb.USD(capPico), "funding_remaining_usd": rundb.USD(left)}, err
}

// loadRun returns the allocation and baseline recorded by allocate.
func (j *job) loadRun() (rundb.Allocation, spend, error) {
	var base spend
	db, err := rundb.OpenReadOnly(j.runDir)
	if err != nil {
		return rundb.Allocation{}, base, err
	}
	defer db.Close()
	row, err := db.Run(j.scope())
	if err != nil {
		return rundb.Allocation{}, base, err
	}
	var saved baseline
	if json.Unmarshal([]byte(row.Extra), &saved) != nil {
		return rundb.Allocation{}, base, model.ErrInvalid
	}
	base = saved.spend
	j.ledgerBound = saved.ProductLedger != ""
	if saved.ProductLedger != "" {
		if j.productLedger != "" && j.productLedger != saved.ProductLedger {
			return rundb.Allocation{}, base, model.ErrConflict
		}
		j.productLedger = saved.ProductLedger
	} else if j.productLedger != "" && base != (spend{}) {
		return rundb.Allocation{}, base, fmt.Errorf("scoped legacy settlement needs a zero baseline: %w", model.ErrConflict)
	}
	a, err := j.alloc(row.StageCapPico, row.InstanceID)
	if err != nil {
		return a, base, err
	}
	if a.ID() != row.AllocationID {
		return a, base, model.ErrConflict
	}
	return a, base, nil
}

func (j *job) settle(ctx context.Context) (settlement, error) {
	a, base, err := j.loadRun()
	if err != nil {
		return settlement{}, err
	}
	rf, err := j.funding.Resolve()
	if err != nil {
		return settlement{}, err
	}
	// The writer lock is held through snapshot, save and settlement: no paid work can overlap.
	st, err := sqlite.Open(ctx, j.data, nil)
	if err != nil {
		return settlement{}, err
	}
	defer st.Close()
	path := filepath.Join(j.runDir, "SETTLEMENT.json")
	var s settlement
	if b, e := os.ReadFile(path); e == nil {
		if json.Unmarshal(b, &s) != nil || s.AllocationID != a.ID() || s.Result.Funding != rf || s.ProductLedger != j.productLedger {
			return s, model.ErrConflict
		}
	} else if !os.IsNotExist(e) {
		return s, e
	} else {
		if err = rundb.VerifyAllocation(j.funding.LedgerPath, a); err != nil {
			return s, err
		}
		var t model.LedgerTotals
		var e error
		if j.productLedger == "" {
			t, e = st.SpaceLedgerTotals(ctx, auth, j.space)
		} else {
			t, e = st.LedgerTotalsInSpace(ctx, auth, j.space, j.productLedger)
			if errors.Is(e, model.ErrNotFound) && j.ledgerBound {
				t, e = model.LedgerTotals{}, nil // allocation cancelled before its first native job
			}
		}
		if e != nil {
			return s, e
		}
		cur := totalsSpend(t)
		delta := cur.minus(base)
		ex := delta.exposure()
		if delta.SettledPico < 0 || delta.UnknownReservePico < 0 || delta.OpenReservePico < 0 || ex.Total() > a.CapPico {
			return s, fmt.Errorf("stage spend %s USD is outside 0..cap %s USD: %w", rundb.USD(ex.Total()), rundb.USD(a.CapPico), model.ErrConflict)
		}
		s = settlement{AllocationID: a.ID(), ProductLedger: j.productLedger, Baseline: base, Current: cur,
			Result: rundb.SettleResult{AllocationID: a.ID(), Exposure: ex, ReleasedPico: a.CapPico - ex.Total(), Funding: rf}}
		b, _ := json.Marshal(s.Result)
		s.ReportSHA = string(ident.HashBytes(b))
		b, _ = json.MarshalIndent(s, "", "  ")
		if err = artifact.WriteFileSync(path, append(b, '\n')); err != nil { // durable BEFORE the ledger append
			return s, err
		}
	}
	return s, rundb.SettleAllocation(s.Result, rf, s.ReportSHA, time.Now())
}

func (j *job) status(ctx context.Context) (map[string]any, error) {
	left, err := j.remaining()
	if err != nil {
		return nil, err
	}
	res := map[string]any{"funding_remaining_usd": rundb.USD(left), "allocated": false}
	a, base, err := j.loadRun()
	if err != nil {
		if errors.Is(err, model.ErrConflict) {
			return nil, err
		}
		return res, nil // no allocation for this stage yet
	}
	cur, err := j.current(ctx)
	if err != nil {
		return nil, err
	}
	_, e := os.Stat(filepath.Join(j.runDir, "SETTLEMENT.json"))
	res["allocated"], res["allocation_id"], res["cap_usd"], res["settlement_saved"] = true, a.ID(), rundb.USD(a.CapPico), e == nil
	res["stage_spend_so_far"] = cur.minus(base)
	res["product_ledger"] = j.productLedger
	return res, nil
}
