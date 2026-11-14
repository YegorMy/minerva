// One-off owner ingestion bridge. Provider calls remain in Morpheus; only the
// aggregate exposure of its product-store ledger is settled into lme-openai.
package owneringest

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
	"sort"
	"strings"
	"syscall"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/extractcfg"
	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/pricetable"
	"aluna/minerva/report"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

const stageCap int64 = 5_000_000_000_000
const fundingCap int64 = 60_000_000_000_000

var auth = model.Auth{Principal: "local-owner", Owner: true, Writable: true}

type manifest struct {
	Version       string            `json:"version"`
	Store         string            `json:"store"`
	ConfigID      string            `json:"extraction_config_id"`
	ProfileID     string            `json:"runner_profile_id"`
	PriceID       string            `json:"price_table_id"`
	Binding       string            `json:"time_binding_sha256"`
	Pins          map[string]string `json:"input_sha256"`
	Windows       int               `json:"windows"`
	Conversations []struct {
		ID        string `json:"id"`
		SourceSHA string `json:"source_sha256"`
		Windows   int    `json:"windows"`
	} `json:"conversations"`
}
type plan struct {
	manifest
	id           ident.SHA256
	runDir       string
	pilot, all   []string
	pilotWindows int
	parsed       extractcfg.Parsed
	settings     runnerconfig.Settings
	prices       *pricetable.Table
	funding      rundb.Funding
}
type settlement struct {
	PlanID    ident.SHA256
	Result    rundb.SettleResult
	ReportSHA string
}

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, args, stdout, nil); err != nil {
		fmt.Fprintln(stderr, "owner-ingest: phase failed; inspect inputs and saved metadata reports; funds are never released automatically")
		return 1
	}
	return 0
}
func execute(ctx context.Context, args []string, out io.Writer, backend runner.Backend) error {
	f := flag.NewFlagSet("minerva-lab owner ingest", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dir := f.String("plan-dir", "", "offline plan directory (required)")
	runDir := f.String("run-dir", "", "one stable execution directory for all phases (required)")
	ledger := f.String("lme-ledger", "", "existing lme-openai ledger, ceiling $60 (required)")
	price := f.String("price-table", "", "pinned Luna price JSON (required)")
	phase := f.String("phase", "prepare", "prepare (no writes), pilot, full, settle")
	hosted := f.Bool("allow-hosted", false, "explicit permission for paid phases; sends source text to the configured provider")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, usageText)
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	} else if err != nil || f.NArg() != 0 {
		return model.ErrInvalid
	}
	if *phase != "prepare" && *phase != "pilot" && *phase != "full" && *phase != "settle" {
		return model.ErrInvalid
	}
	for _, v := range []*string{dir, runDir, ledger, price} {
		if *v == "" {
			return model.ErrInvalid
		}
		var err error
		*v, err = filepath.Abs(*v)
		if err != nil {
			return err
		}
	}
	p, err := load(*dir, *runDir, *ledger, *price)
	if err != nil {
		return err
	}
	switch *phase {
	case "prepare":
		ro, err := sqlite.OpenContentReadOnly(ctx, p.Store, nil)
		if err != nil {
			return err
		}
		defer ro.Close()
		st, err := ro.ContentStore(ctx)
		if err != nil {
			return err
		}
		if err = p.verifySources(ctx, st); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{"plan_id": p.id, "config_id": p.ConfigID, "pilot_conversations": p.pilot, "pilot_windows": p.pilotWindows, "full_windows": p.Windows, "concurrency": 16, "allocation_usd": "5", "funding_ceiling_usd": "60", "store_ledger": p.scope(), "allocation_created": false})
	case "settle":
		s, err := p.settle(ctx)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(s)
	default:
		if !*hosted {
			return model.ErrDenied
		}
		if *phase == "full" {
			if _, err = os.Stat(filepath.Join(p.runDir, "pilot-REPORT.json")); err != nil {
				return model.ErrConflict
			}
		}
		if backend == nil {
			backend, err = runnerconfig.New(p.settings, runnerconfig.Options{AllowHosted: true})
			if err != nil {
				return err
			}
		}
		if model.RunnerProfileDigest(backend.Profile()) != p.ProfileID {
			return model.ErrConflict
		}
		r, runErr := p.drive(ctx, *phase, backend)
		if r.ReportVersion != 0 {
			if err = json.NewEncoder(out).Encode(r); err != nil {
				return err
			}
		}
		if runErr != nil {
			return runErr
		}
		if r.Status != "ok" {
			return model.ErrConflict
		}
		return nil
	}
}

func load(dir, runDir, ledger, pricePath string) (*plan, error) {
	if info, e := os.Stat(ledger); e != nil || !info.Mode().IsRegular() {
		return nil, model.ErrInvalid
	}
	raw, err := os.ReadFile(filepath.Join(dir, "PLAN.json"))
	if err != nil {
		return nil, err
	}
	p := &plan{runDir: runDir, funding: rundb.Funding{Source: rundb.FundingLMEOpenAI, LedgerPath: ledger, TotalCapPico: fundingCap}}
	if json.Unmarshal(raw, &p.manifest) != nil || p.Version != "owner-ingest-plan/1" || !filepath.IsAbs(p.Store) {
		return nil, model.ErrInvalid
	}
	if info, err := os.Stat(filepath.Join(p.Store, "minerva.db")); err != nil || !info.Mode().IsRegular() {
		return nil, model.ErrInvalid
	}
	cfgRaw, err := os.ReadFile(filepath.Join(dir, "extract-config.json"))
	if err != nil {
		return nil, err
	}
	// All profile derivation here is offline, including prepare and settlement.
	p.parsed, err = extractcfg.Parse(cfgRaw, extractcfg.Env{
		ReadFile: func(path string) ([]byte, error) {
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			return os.ReadFile(path)
		},
		Profile: func(path string) (runner.Profile, error) {
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			b, e := os.ReadFile(path)
			if e != nil {
				return runner.Profile{}, e
			}
			if string(ident.HashBytes(b)) != p.Pins["runner_config"] {
				return runner.Profile{}, model.ErrConflict
			}
			p.settings, e = runnerconfig.Parse(b)
			if e != nil {
				return runner.Profile{}, e
			}
			be, e := runnerconfig.New(p.settings, runnerconfig.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "offline-profile-only", true }})
			if e != nil {
				return runner.Profile{}, e
			}
			return be.Profile(), nil
		},
	})
	if err != nil {
		return nil, err
	}
	if p.parsed.Config.ID() != p.ConfigID || p.parsed.Config.RunnerProfileID != p.ProfileID || p.parsed.Config.TimeBindingSHA256 != p.Binding || p.parsed.Budget.Mode != "metered" || p.parsed.Budget.MaxCallsPerWork != 2 {
		return nil, model.ErrConflict
	}
	b, err := os.ReadFile(pricePath)
	if err != nil {
		return nil, err
	}
	if string(ident.HashBytes(b)) != p.Pins["price_table"] {
		return nil, model.ErrConflict
	}
	p.prices, err = pricetable.Parse(b)
	if err != nil {
		return nil, err
	}
	if p.prices.PriceTableID() != p.PriceID {
		return nil, model.ErrConflict
	}
	if _, err = p.prices.Reserve(p.parsed.Config.RunnerProfile, runner.Request{Limits: p.parsed.Template.Limits}); err != nil {
		return nil, err
	}
	scopeRaw, err := os.ReadFile(filepath.Join(dir, "sol-owner-pilot-scope.txt"))
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	n := 0
	for _, c := range p.Conversations {
		if c.ID == "" || c.SourceSHA == "" || c.Windows < 0 {
			return nil, model.ErrInvalid
		}
		if _, ok := counts[c.ID]; ok {
			return nil, model.ErrInvalid
		}
		counts[c.ID] = c.Windows
		p.all = append(p.all, c.ID)
		n += c.Windows
	}
	if n != p.Windows || n == 0 {
		return nil, model.ErrInvalid
	}
	seen := map[string]bool{}
	for _, id := range strings.Fields(string(scopeRaw)) {
		v, ok := counts[id]
		if !ok || seen[id] {
			return nil, model.ErrInvalid
		}
		seen[id] = true
		p.pilot = append(p.pilot, id)
		p.pilotWindows += v
	}
	if p.pilotWindows < 10 || p.pilotWindows > 20 {
		return nil, model.ErrInvalid
	}
	sort.Strings(p.pilot)
	p.id, err = ident.HashArray("owner-ingest/1", string(ident.HashBytes(raw)), string(ident.HashBytes(cfgRaw)), string(ident.HashBytes(scopeRaw)), ledger)
	return p, err
}
func (p *plan) scope() string { return "owner-ingest:" + string(p.id) + ":p2" }
func (p *plan) verifySources(ctx context.Context, st *sqlite.Store) error {
	for _, c := range p.Conversations {
		m, status, err := st.ReadManifest(ctx, auth, "owner", c.ID)
		if err != nil {
			return err
		}
		if status != model.ReadOK || m.SourceDigest != c.SourceSHA || m.TimeBindingSHA256 != p.Binding {
			return model.ErrConflict
		}
	}
	return nil
}
func (p *plan) open(ctx context.Context) (*sqlite.Store, error) {
	b, err := blobfs.New(filepath.Join(p.Store, "blobs"))
	if err != nil {
		return nil, err
	}
	return sqlite.Open(ctx, p.Store, b)
}

func (p *plan) fund() (rundb.Allocation, error) {
	db, err := rundb.Open(p.runDir)
	if err != nil {
		return rundb.Allocation{}, err
	}
	defer db.Close()
	root, err := filepath.EvalSymlinks(p.runDir)
	if err != nil {
		return rundb.Allocation{}, err
	}
	a := rundb.Allocation{Scope: p.scope(), Stage: "owner-p2", CapPico: stageCap, CallsCap: p.Windows * 2, Funding: p.funding, Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "run.db", ParentPlanID: p.id}}
	row, err := db.EnsureStandaloneRun(rundb.RunSpec{Scope: a.Scope, Kind: a.Stage, PlanSHA: p.id, AllocationID: a.ID(), StageCapPico: stageCap, CallsCap: a.CallsCap, Billing: rundb.BillingMetered, MaxAttempts: 2, Extra: string(p.id), Funding: p.funding})
	if err != nil {
		return a, err
	}
	a.Binding.InstanceID = row.InstanceID
	if _, err = rundb.SealAllocation(a, time.Now()); err != nil {
		return a, err
	}
	if err = db.BindAllocation(a); err != nil {
		return a, err
	}
	if err = rundb.VerifyAllocation(p.funding.LedgerPath, a); err != nil {
		return a, err
	}
	return a, pinJSON(filepath.Join(p.runDir, "ALLOCATION.json"), a)
}
func (p *plan) drive(ctx context.Context, phase string, backend runner.Backend) (report.Report, error) {
	st, err := p.open(ctx)
	if err != nil {
		return report.Report{}, err
	}
	defer st.Close()
	if _, e := os.Stat(filepath.Join(p.runDir, "SETTLEMENT.json")); !os.IsNotExist(e) {
		return report.Report{}, model.ErrConflict
	}
	if err = p.verifySources(ctx, st); err != nil {
		return report.Report{}, err
	}
	scope := p.pilot
	if phase == "full" {
		scope = p.all
	}
	spec := model.JobSpec{SpaceID: "owner", Principal: auth.Principal, Config: p.parsed.Config, ConfigID: p.ConfigID, Scope: scope, LedgerID: p.scope(), PriceTableID: p.PriceID, Budget: model.BudgetLimits{Mode: model.BudgetMetered, MaxMeteredPico: model.Cap(stageCap), MaxCallsPerWork: 2}}
	var jobID string
	jobPath := filepath.Join(p.runDir, phase+"-job.json")
	if b, e := os.ReadFile(jobPath); e == nil {
		if json.Unmarshal(b, &jobID) != nil || jobID == "" {
			return report.Report{}, model.ErrInvalid
		}
	} else if os.IsNotExist(e) {
		job, e := st.CreateJob(ctx, auth, spec)
		if e != nil {
			return report.Report{}, e
		}
		jobID = job.ID
		if err = pinJSON(jobPath, jobID); err != nil {
			return report.Report{}, err
		}
	} else {
		return report.Report{}, e
	}
	// A durable product ledger/job exists before aggregate funding. Missing
	// accounting at settlement is an error, never inferred as zero spend.
	if _, err = p.fund(); err != nil {
		return report.Report{}, err
	}
	ex, err := morpheus.New(auth, st, morpheus.BackendGenerator(backend), p.prices, nil, morpheus.Config{Owner: "owner-ingest", Template: &p.parsed.Template, Apply: st, CallTimeout: 600 * time.Second})
	if err != nil {
		return report.Report{}, err
	}
	d, err := morpheus.NewDriver(ex, st, morpheus.DriverConfig{Auth: auth, Space: "owner", JobID: jobID, Spec: &spec, Concurrency: 16})
	if err != nil {
		return report.Report{}, err
	}
	_, runErr := d.Run(ctx) // joins all calls and finalizes measured usage before returning
	if err = st.Close(); err != nil {
		return report.Report{}, err
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	ro, err := sqlite.OpenReadOnly(rctx, p.Store, nil)
	if err != nil {
		return report.Report{}, err
	}
	defer ro.Close()
	snap, err := ro.ReadJobSnapshot(rctx, auth, jobID)
	if err != nil {
		return report.Report{}, err
	}
	r, err := report.BuildReport(snap, report.ReportMeta{Command: "run", GeneratedAt: time.Unix(0, 0)})
	if err != nil {
		return r, err
	}
	if err = replaceJSON(filepath.Join(p.runDir, phase+"-REPORT.json"), r); err != nil {
		return r, err
	}
	return r, runErr
}

func (p *plan) settle(ctx context.Context) (settlement, error) {
	var a rundb.Allocation
	b, err := os.ReadFile(filepath.Join(p.runDir, "ALLOCATION.json"))
	if err != nil {
		return settlement{}, err
	}
	if json.Unmarshal(b, &a) != nil {
		return settlement{}, model.ErrInvalid
	}
	rf, err := p.funding.Resolve()
	if err != nil {
		return settlement{}, err
	}
	af, err := a.Funding.Resolve()
	if err != nil || af != rf || a.Scope != p.scope() || a.CapPico != stageCap || a.CallsCap != p.Windows*2 || a.Binding.ParentPlanID != p.id {
		return settlement{}, model.ErrConflict
	}
	root, err := filepath.EvalSymlinks(p.runDir)
	if err != nil || root != a.Binding.CanonicalRoot {
		return settlement{}, model.ErrConflict
	}
	// Hold the existing store writer lock through snapshot/save/settlement. Recovery
	// makes expired intents explicit; it performs no model calls. New paid work
	// cannot overlap closing the allocation.
	st, err := p.open(ctx)
	if err != nil {
		return settlement{}, err
	}
	defer st.Close()
	path := filepath.Join(p.runDir, "SETTLEMENT.json")
	var s settlement
	if b, e := os.ReadFile(path); e == nil {
		if json.Unmarshal(b, &s) != nil || s.PlanID != p.id || s.Result.AllocationID != a.ID() || s.Result.Funding != rf {
			return s, model.ErrConflict
		}
	} else if !os.IsNotExist(e) {
		return s, e
	} else {
		if err = rundb.VerifyAllocation(p.funding.LedgerPath, a); err != nil {
			return s, err
		}
		totals, e := st.LedgerTotals(ctx, auth, p.scope())
		if e != nil {
			return s, e
		}
		exposure := rundb.Exposure{SettledPico: totals.MeteredPicoUSD, UnknownReservePico: totals.UnknownReservedPico, OpenReservePico: totals.OpenReservedPico}
		if exposure.Total() < 0 || exposure.Total() > stageCap {
			return s, model.ErrConflict
		}
		s = settlement{PlanID: p.id, Result: rundb.SettleResult{AllocationID: a.ID(), Exposure: exposure, ReleasedPico: stageCap - exposure.Total(), Funding: rf}}
		b, _ := json.Marshal(s.Result)
		s.ReportSHA = string(ident.HashBytes(b))
		if err = pinJSON(path, s); err != nil {
			return s, err
		} // durable BEFORE aggregate append
	}
	return s, rundb.SettleAllocation(s.Result, rf, s.ReportSHA, time.Now())
}
func pinJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if old, e := os.ReadFile(path); e == nil {
		if string(old) != string(b) {
			return model.ErrConflict
		}
		return nil
	} else if !os.IsNotExist(e) {
		return e
	}
	return artifact.WriteFileSync(path, b)
}
func replaceJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".owner-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return artifact.SyncDir(filepath.Dir(path))
}

// usageText is the --help text.
const usageText = `Usage: minerva-lab owner ingest --plan-dir DIR --run-dir DIR --lme-ledger FILE --price-table FILE [--phase prepare|pilot|full|settle] [--allow-hosted]

One owner ChatGPT store: pilot16 windows then full, K16, one allocation $5 under the existing $60 ceiling. prepare is the default and writes nothing; it reads pins, source metadata and sol-owner-pilot-scope.txt (whole conversations, 10..20 windows). Paid phases require --allow-hosted. Repeat the same phase/paths after interruption: accepted outputs replay; unknowns are not resent. full requires a saved pilot report. No automatic retries, embeddings or index builds.
settle performs no model calls: recover the idle store, snapshot ONE common ledger, save SETTLEMENT.json durably and settle its aggregate once. Unknown/open reserves stay charged; only unused cap is released. Saved settlement blocks further paid phases. Allocation stays open between pilot/full and after cancellation/failure. run.db has allocation identity only, no duplicated per-attempt charges.
JSON stdout and private metadata files (0600, directory0700) contain IDs/counts/money, never source/model text. No progress logging. Errors exit nonzero; holes also exit nonzero after saving the report. --help/-h are side-effect-free.

Example: minerva-lab owner ingest --plan-dir ./dry-run-v1 --run-dir ./ingest --lme-ledger ./ledger.jsonl --price-table ./price.json --phase prepare`
