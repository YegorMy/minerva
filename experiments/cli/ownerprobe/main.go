// Command minerva-lab owner probe samples frozen Batch inputs into a private sandbox.
// It never writes canonical sources or beliefs. Paid calls use the existing rundb.
package ownerprobe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"aluna/minerva/experiments/evalkit/attempt"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
	"aluna/minerva/storage"
)

const help = `minerva-lab owner probe: ten frozen windows, isolated extraction and replayable semantic judge.

Usage:
  minerva-lab owner probe --phase prepare --batch-plan FILE --data STORE --workspace NEW_DIR
  minerva-lab owner probe --phase extract|judge --workspace DIR --run-dir NEW_OR_SAME_DIR
    --runner-config FILE --price-table FILE --ledger FILE --max-usd DECIMAL
    [--prompt FILE --schema FILE] [--concurrency 4] [--dry-run] [--allow-hosted]
  minerva-lab owner probe --help | -h

prepare reads canonical captures/slices through an immutable read-only store, selects ten
indices evenly across the frozen Batch plan, verifies exact wire inputs, and writes snapshot.json
mode0600 in workspace0700. It makes no network calls and changes no canonical data.
extract reuses the frozen prompt/schema/model inputs, writes only its private run.db and local
reports, validates items/quotes/dates with the product mapper, and applies NO canonical facts.
judge reads saved extraction results from workspace/extract (required run-dir for extraction),
uses --prompt and --schema (required for judge) against the frozen source and ALL extracted items.
Use a NEW judge run-dir to change prompt/settings. Repeating the same run reuses finished tasks;
changed request/settings/cap refuse identity drift. Unknown outcomes are retained, never retried.
--ledger is the existing big-memory funding ledger ($100 aggregate); stage allocations/caps use
rundb. --max-usd is required, positive. --concurrency is 1..10, default4. At most ten paid calls per
stage, one attempt each, timeout10m; reserve covers full encoded prompt plus output before dispatch.
--dry-run validates requests/settings/prices and prints counts/reserves only; no credentials,
DB/ledger writes or calls. --allow-hosted explicitly allows sending private source/output to the
configured remote service. Live extraction runner must be openai-compatible, not Batch. Reports
contain private text and must stay local; stdout prints metadata only. No main-store writes.

Example: minerva-lab owner probe --phase prepare --batch-plan ./batch/PLAN.json --data ./store --workspace ./probe
`

type item struct {
	Index   int
	Work    model.WorkEpoch
	Request runner.Request
	Window  model.WindowRef
	Texts   []string
	Home    string
}
type snapshot struct {
	Version, ParentPlan string
	Items               []item
}
type frozenPlan struct {
	ID      string
	Entries []struct {
		Work    model.WorkEpoch
		Request runner.Request
	}
}
type options struct {
	phase, batch, data, workspace, runDir, config, price, ledger, maxUSD, prompt, schema string
	concurrency                                                                          int
	dry, hosted                                                                          bool
}

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func raw(v any) []byte     { b, _ := json.Marshal(v); return b }
func save(p string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(p, append(b, '\n'), 0600)
}
func readJSON(p string, v any) error {
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if e := execute(ctx, args, stdout); e != nil {
		fmt.Fprintln(stderr, "minerva-lab owner probe:", e)
		return 1
	}
	return 0
}
func execute(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("minerva-lab owner probe", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var o options
	f.StringVar(&o.phase, "phase", "", "")
	f.StringVar(&o.batch, "batch-plan", "", "")
	f.StringVar(&o.data, "data", "", "")
	f.StringVar(&o.workspace, "workspace", "", "")
	f.StringVar(&o.runDir, "run-dir", "", "")
	f.StringVar(&o.config, "runner-config", "", "")
	f.StringVar(&o.price, "price-table", "", "")
	f.StringVar(&o.ledger, "ledger", "", "")
	f.StringVar(&o.maxUSD, "max-usd", "", "")
	f.StringVar(&o.prompt, "prompt", "", "")
	f.StringVar(&o.schema, "schema", "", "")
	f.IntVar(&o.concurrency, "concurrency", 4, "")
	f.BoolVar(&o.dry, "dry-run", false, "")
	f.BoolVar(&o.hosted, "allow-hosted", false, "")
	if e := f.Parse(args); errors.Is(e, flag.ErrHelp) {
		_, e = io.WriteString(out, help)
		return e
	} else if e != nil || f.NArg() != 0 {
		return errors.New("invalid arguments; see --help")
	}
	if o.workspace == "" || o.concurrency < 1 || o.concurrency > 10 {
		return errors.New("workspace/concurrency required; see --help")
	}
	var e error
	o.workspace, e = filepath.Abs(o.workspace)
	if e != nil {
		return e
	}
	if o.phase == "prepare" {
		if o.batch == "" || o.data == "" || o.dry {
			return errors.New("prepare requires batch-plan/data, no dry-run")
		}
		s, e := prepare(ctx, o)
		if e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(map[string]any{"windows": len(s.Items), "snapshot_sha256": hash(raw(s))})
	}
	if o.phase != "extract" && o.phase != "judge" {
		return errors.New("phase must be prepare, extract or judge")
	}
	if o.runDir == "" || o.config == "" || o.price == "" || o.ledger == "" {
		return errors.New("run-dir/config/price/ledger required")
	}
	o.runDir, e = filepath.Abs(o.runDir)
	if e != nil {
		return e
	}
	o.ledger, e = filepath.Abs(o.ledger)
	if e != nil {
		return e
	}
	if o.phase == "extract" && o.runDir != filepath.Join(o.workspace, "extract") {
		return errors.New("extract run-dir must be workspace/extract")
	}
	return stage(ctx, o, out)
}

func prepare(ctx context.Context, o options) (snapshot, error) {
	var s snapshot
	var p frozenPlan
	if e := readJSON(o.batch, &p); e != nil {
		return s, e
	}
	if len(p.Entries) < 10 {
		return s, errors.New("need at least ten frozen entries")
	}
	ro, e := sqlite.OpenContentReadOnly(ctx, o.data, nil)
	if e != nil {
		return s, e
	}
	defer ro.Close()
	st, e := ro.ContentStore(ctx)
	if e != nil {
		return s, e
	}
	auth := model.Auth{Principal: "local-owner", Owner: true}
	s.Version = "owner-probe/1"
	s.ParentPlan = p.ID
	for i := 0; i < 10; i++ {
		idx := i * (len(p.Entries) - 1) / 9
		en := p.Entries[idx]
		cp, e := st.LoadCapture(ctx, auth, en.Work)
		if e != nil {
			return s, e
		}
		if !bytes.Equal(cp.Input, []byte(en.Request.Input)) {
			return s, errors.New("frozen input differs from canonical capture")
		}
		var wire model.WireConversation
		if e = json.Unmarshal(cp.Input, &wire); e != nil {
			return s, e
		}
		it := item{Index: idx, Work: en.Work, Request: en.Request, Window: cp.Window, Home: wire.ContextID}
		if e = storage.WithSliceReader(ctx, st, auth, func(read storage.SliceReader) error {
			for _, sl := range cp.Window.Slices {
				b, e := read(sl)
				if e != nil {
					return e
				}
				it.Texts = append(it.Texts, string(b))
			}
			return nil
		}); e != nil {
			return s, e
		}
		s.Items = append(s.Items, it)
	}
	if e = os.Mkdir(o.workspace, 0700); e != nil {
		return s, e
	}
	return s, save(filepath.Join(o.workspace, "snapshot.json"), s)
}

type task struct {
	Request runner.Request
	FP      string
	Reserve int64
	Item    item
}

func stage(ctx context.Context, o options, out io.Writer) error {
	var s snapshot
	if e := readJSON(filepath.Join(o.workspace, "snapshot.json"), &s); e != nil {
		return e
	}
	if s.Version != "owner-probe/1" || len(s.Items) != 10 {
		return errors.New("invalid snapshot")
	}
	settings, e := runnerconfig.Read(o.config)
	if e != nil {
		return e
	}
	if settings.Provider != runnerconfig.ProviderOpenAICompatible {
		return errors.New("probe uses synchronous openai-compatible runner")
	}
	env := runnerconfig.Options{AllowHosted: o.hosted}
	if o.dry {
		env.AllowHosted = true
		env.LookupEnv = func(string) (string, bool) { return "offline", true }
	}
	be, e := runnerconfig.New(settings, env)
	if e != nil {
		return e
	}
	pb, e := os.ReadFile(o.price)
	if e != nil {
		return e
	}
	prices, e := pricetable.Parse(pb)
	if e != nil {
		return e
	}
	cap, e := pricetable.DecimalUSDToPico(o.maxUSD, false)
	if e != nil || cap <= 0 {
		return errors.New("positive max-usd required")
	}
	tasks, e := makeTasks(o, s, be.Profile(), prices)
	if e != nil {
		return e
	}
	if len(tasks) == 0 {
		return errors.New("no usable extraction outputs to judge")
	}
	total := int64(0)
	for _, t := range tasks {
		total += t.Reserve
	}
	if total > cap {
		return errors.New("stage cap is below worst-case reserves")
	}
	planSHA := ident.SHA256(hash(raw(struct {
		Snapshot, Phase, Profile, Price string
		Requests                        []task
	}{hash(raw(s)), o.phase, model.RunnerProfileDigest(be.Profile()), prices.PriceTableID(), tasks})))
	if o.dry {
		return json.NewEncoder(out).Encode(map[string]any{"tasks": len(tasks), "reserve_usd": rundb.USD(total), "cap_usd": rundb.USD(cap), "plan_sha256": planSHA})
	}
	db, e := rundb.Open(o.runDir)
	if e != nil {
		return e
	}
	defer db.Close()
	scope := "owner-probe:" + o.runDir
	funding := rundb.Funding{Source: rundb.FundingBigMemory, LedgerPath: o.ledger, TotalCapPico: rundb.BigMemoryTotalCapPico}
	alloc := rundb.Allocation{Scope: scope, Stage: o.phase, CapPico: cap, CallsCap: 10, Funding: funding, Binding: rundb.ExecBinding{RunDBID: "run.db", ParentPlanID: planSHA}}
	row, e := db.EnsureStandaloneRun(rundb.RunSpec{Scope: scope, Kind: o.phase, PlanSHA: planSHA, AllocationID: alloc.ID(), StageCapPico: cap, CallsCap: 10, Billing: rundb.BillingMetered, MaxAttempts: 1, Funding: funding})
	if e != nil {
		return e
	}
	if e = save(filepath.Join(o.runDir, "TASKS.json"), tasks); e != nil {
		return e
	}
	if e = save(filepath.Join(o.runDir, "PROFILE.json"), be.Profile()); e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(o.runDir, "PRICE.json"), pb, 0600); e != nil {
		return e
	}
	alloc.Binding.CanonicalRoot, e = filepath.EvalSymlinks(o.runDir)
	if e != nil {
		return e
	}
	alloc.Binding.InstanceID = row.InstanceID
	if e = db.BindAllocation(alloc); e != nil {
		return e
	}
	if _, e = rundb.SealAllocation(alloc, time.Now()); e != nil {
		return e
	}
	specs := make([]rundb.TaskSpec, len(tasks))
	for i, t := range tasks {
		specs[i] = rundb.TaskSpec{TaskID: t.Request.TaskID, Kind: o.phase, Scope: scope, QID: fmt.Sprint(t.Item.Index), RequestSHA: ident.SHA256(t.FP), State: rundb.StateUnrun}
	}
	if e = db.AddTasks(specs); e != nil {
		return e
	}
	sem := make(chan struct{}, o.concurrency)
	errs := make(chan error, len(tasks))
	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Add(1)
		go func(t task) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs <- attempt.RunTask(ctx, db, be, attempt.Task{TaskID: t.Request.TaskID, RunnerFP: t.FP, ReservePico: t.Reserve, Request: t.Request}, attempt.Options{Timeout: 10 * time.Minute, Classify: func(_ rundb.Admission, r runner.Result, err error) rundb.FinishIn {
				status := string(rundb.StateFailed)
				if r.Status == runner.StatusOK {
					status = string(rundb.StateAccepted)
				} else if r.Status == runner.StatusUnknown {
					status = string(rundb.StateUnknown)
				} else if r.Status == runner.StatusCancelled {
					status = rundb.StatusCancelled
				}
				if err != nil {
					status = string(rundb.StateFailed)
				}
				cost, known := prices.Cost(be.Profile(), r.Usage)
				return rundb.FinishIn{Status: status, ErrorCode: string(r.ErrorCode), OutputJSON: string(raw(r)), OutputSHA: ident.SHA256(hash(raw(r))), CostPico: cost, CostKnown: known}
			}})
		}(t)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	report, e := reportStage(db, scope, tasks, o.phase)
	if e != nil {
		return e
	}
	if e = save(filepath.Join(o.runDir, "REPORT.json"), report); e != nil {
		return e
	}
	sr, e := db.Settle(scope, time.Now())
	if e != nil {
		return e
	}
	rf, e := funding.Resolve()
	if e != nil {
		return e
	}
	if e = rundb.SettleAllocation(sr, rf, hash(raw(report)), time.Now()); e != nil {
		return e
	}
	return json.NewEncoder(out).Encode(map[string]any{"phase": o.phase, "tasks": len(tasks), "states": report.States, "accepted_facts": report.AcceptedFacts, "rejected_facts": report.RejectedFacts, "known_usd": rundb.USD(sr.SettledPico), "unknown_reserve_usd": rundb.USD(sr.UnknownReservePico), "open_reserve_usd": rundb.USD(sr.OpenReservePico)})
}
