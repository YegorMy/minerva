// One-off owner ingestion launcher. Morpheus records and caps paid attempts
// in the product store that owns the jobs.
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

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
	"github.com/YegorMy/minerva/extractcfg"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/pricetable"
	"github.com/YegorMy/minerva/report"
	"github.com/YegorMy/minerva/runner"
	runnerconfig "github.com/YegorMy/minerva/runner/config"
)

const stageCap int64 = 5_000_000_000_000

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
}

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, args, stdout, nil); err != nil {
		fmt.Fprintln(stderr, "owner-ingest: phase failed; inspect inputs and saved metadata reports")
		return 1
	}
	return 0
}
func execute(ctx context.Context, args []string, out io.Writer, backend runner.Backend) error {
	f := flag.NewFlagSet("minerva-lab owner ingest", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dir := f.String("plan-dir", "", "offline plan directory (required)")
	runDir := f.String("run-dir", "", "one stable execution directory for all phases (required)")
	price := f.String("price-table", "", "pinned Luna price JSON (required)")
	phase := f.String("phase", "prepare", "prepare (no writes), pilot, full")
	hosted := f.Bool("allow-hosted", false, "explicit permission for paid phases; sends source text to the configured provider")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, usageText)
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	} else if err != nil || f.NArg() != 0 {
		return model.ErrInvalid
	}
	if *phase != "prepare" && *phase != "pilot" && *phase != "full" {
		return model.ErrInvalid
	}
	for _, v := range []*string{dir, runDir, price} {
		if *v == "" {
			return model.ErrInvalid
		}
		var err error
		*v, err = filepath.Abs(*v)
		if err != nil {
			return err
		}
	}
	p, err := load(*dir, *runDir, *price)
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
		return json.NewEncoder(out).Encode(map[string]any{"plan_id": p.id, "config_id": p.ConfigID, "pilot_conversations": p.pilot, "pilot_windows": p.pilotWindows, "full_windows": p.Windows, "concurrency": 16, "stage_cap_usd": "5", "store_ledger": p.scope(), "financial_protocol": rundb.FinancialProtocol})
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

func load(dir, runDir, pricePath string) (*plan, error) {
	// A retired bridge directory must not create a job in the native store.
	for _, name := range []string{"run.db", "ALLOCATION.json", "SETTLEMENT.json"} {
		if _, err := os.Stat(filepath.Join(runDir, name)); err == nil {
			return nil, ident.Fail(ident.CodeIdentityDrift, "owner ingest financial protocol: use a new run directory or the pinned legacy binary")
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "PLAN.json"))
	if err != nil {
		return nil, err
	}
	p := &plan{runDir: runDir}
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
	// All profile derivation here is offline, including prepare.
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
	p.id, err = ident.HashArray("owner-ingest-local-budget/1", rundb.FinancialProtocol, string(ident.HashBytes(raw)), string(ident.HashBytes(cfgRaw)), string(ident.HashBytes(scopeRaw)))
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

func (p *plan) drive(ctx context.Context, phase string, backend runner.Backend) (report.Report, error) {
	if err := pinJSON(filepath.Join(p.runDir, "PLAN-ID.json"), p.id); err != nil {
		return report.Report{}, err
	}
	st, err := p.open(ctx)
	if err != nil {
		return report.Report{}, err
	}
	defer st.Close()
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
const usageText = `Usage: minerva-lab owner ingest --plan-dir DIR --run-dir DIR --price-table FILE [--phase prepare|pilot|full] [--allow-hosted]

One owner ChatGPT store: pilot16 windows then full, K16, one native ledger capped at $5 across both phases. prepare is the default and writes nothing; it reads pins, source metadata and sol-owner-pilot-scope.txt (whole conversations, 10..20 windows). Paid phases require --allow-hosted. Repeat the same phase/paths after interruption: accepted outputs replay; unknowns are not resent. full requires a saved pilot report. No automatic retries, embeddings or index builds.
Financial protocol: rundb-local-budget/1. Morpheus reserves and records each attempt in the same product-store transaction as its job. Independent stores have independent caps. No external funding ledger or settlement is needed. Retired bridge run directories are refused; inspect or finish them with their pinned legacy binary.
JSON stdout and private metadata files (0600, directory0700) contain IDs/counts/money, never source/model text. No progress logging. Errors exit nonzero; holes also exit nonzero after saving the report. --help/-h are side-effect-free.

Example: minerva-lab owner ingest --plan-dir ./dry-run-v1 --run-dir ./ingest --price-table ./price.json --phase prepare`
