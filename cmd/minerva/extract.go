package main

// `minerva extract run|status|resume` (RFC-014 P2.4a). This file is the CLI boundary only:
// flags, file reads, pre-admission validation, exit codes and the JSON/--report output. The
// extraction itself is the injected extractDeps.Run (morpheus.Driver, part 2); the CLI holds
// no extraction or write logic of its own.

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
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"aluna/minerva/extractcfg"
	"aluna/minerva/model"
	"aluna/minerva/morpheus"
	"aluna/minerva/pricetable"
	"aluna/minerva/report"
	"aluna/minerva/runner"
)

const (
	maxConfigFile = 64 << 10
	maxPriceFile  = 64 << 10
	maxAuxFile    = 1 << 20 // prompt and schema
	maxScopeFile  = 8 << 20
	maxScopeIDs   = 200_000
	maxScopeIDLen = 256
)

// exitError makes main return a specific exit code (RFC-014 P2.4a: 0/1/2/3).
type exitError struct {
	Code int
	Msg  string
}

func (e *exitError) Error() string { return e.Msg }

// exitCode maps an error to the process exit code.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return 1
}

// extractRequest is what the extract commands hand to the driver seam after every
// pre-admission validation passed.
type extractRequest struct {
	Command, Space, JobID, DataDir string
	Scope                          []string
	Config                         *extractcfg.Parsed
	Generator                      morpheus.Generator
	Budget                         *model.BudgetLimits
	LedgerID                       string
	Price                          *pricetable.Table
	AllowHosted                    bool
	Concurrency                    int
	CallTimeout                    time.Duration
	Now                            time.Time
	BatchDir                       string
	BatchLimits                    morpheus.BatchLimits
	LeaseTTL                       time.Duration // 0: the executor default
}

// extractDeps are the injectable dependencies of the extract commands.
type extractDeps struct {
	Generator    func(runnerConfig string, allowHosted bool) (morpheus.Generator, error)
	Now          func() time.Time
	Run          func(ctx context.Context, req extractRequest, progress io.Writer) (report.Report, error)
	Status       func(ctx context.Context, req extractRequest) (report.Report, error)
	BatchPrepare func(context.Context, extractRequest) (morpheus.BatchSummary, error)
}

func prodExtractDeps() extractDeps {
	return extractDeps{
		Generator: func(path string, allowHosted bool) (morpheus.Generator, error) {
			b, err := loadRunner(path, allowHosted)
			if err != nil {
				return nil, err
			}
			return morpheus.BackendGenerator(b), nil
		},
		Now:          time.Now,
		Run:          prodRun,
		Status:       prodStatus,
		BatchPrepare: prodBatchPrepare,
	}
}

func extractFlags(name string, f *flag.FlagSet, o *commandOptions) {
	f.StringVar(&o.space, "space", "", "namespace the job works in (required)")
	f.StringVar(&o.reportPath, "report", "", "also write the report JSON here (0600, temporary file + rename; the directory must exist)")
	switch name {
	case "extract status", "extract queue":
		f.StringVar(&o.jobID, "job", "", "job ID to report (required)")
		return
	case "extract run":
		f.StringVar(&o.jobID, "job", "", "load and verify this existing job; empty creates a new job")
		f.StringVar(&o.scopeFile, "scope-file", "", "conversation IDs, one per line (required)")
		f.StringVar(&o.configPath, "config", "", "extract-config/1 JSON, at most 64 KiB (required)")
		f.StringVar(&o.ledger, "ledger", "", "ledger ID the job spends from (required)")
		f.DurationVar(&o.callTimeout, "call-timeout", 600*time.Second, "deadline of each single model call, e.g. 10m (must be positive); a call that hits it is an unknown hole and the run continues")
	case "extract resume":
		f.StringVar(&o.jobID, "job", "", "job ID to finish (required)")
		f.StringVar(&o.configPath, "config", "", "optional override: extract-config/1 JSON, validated and compared with the job pins")
		f.StringVar(&o.ledger, "ledger", "", "optional override: ledger ID, compared with the job pin")
	}
	f.StringVar(&o.priceTable, "price-table", "", "price-table/1 JSON (metered budgets only)")
	f.StringVar(&o.maxCalls, "max-calls", "", "call cap (subscription budgets only)")
	f.StringVar(&o.maxUSD, "max-usd", "", "USD cap as a decimal string, at most 12 fractional digits (metered budgets only)")
	f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a non-loopback runner endpoint; sends conversation text to a remote service")
	f.DurationVar(&o.timeout, "timeout", 0, "overall deadline, e.g. 2h (0: none)")
	f.IntVar(&o.concurrency, "concurrency", 1, "parallel model generation windows, from 1 to 32 (default 1); apply stays in window order")
	f.BoolVar(&o.retry, "retry", false, "paid retry of failed windows (unsupported: refused)")
	f.BoolVar(&o.retryStale, "retry-stale", false, "paid retry of stale windows (unsupported: refused)")
	f.BoolVar(&o.enableReplacement, "enable-replacement", false, "replacement of installed memory (unsupported: refused)")
}

// writeErrorBody prints the single JSON error document.
func writeErrorBody(out io.Writer, code string, reason model.ReasonCode, message string) {
	e := map[string]string{"code": code, "reason": string(reason)}
	if message != "" {
		e["message"] = message
	}
	b, _ := json.Marshal(map[string]any{"report_version": report.Version, "error": e})
	out.Write(append(b, '\n'))
}

// refusal is an error whose text is written by Minerva itself (no source, prompt, output or
// secret content), so it may be shown to the operator.
type refusal struct{ msg string }

func (r *refusal) Error() string { return r.msg }
func (r *refusal) Unwrap() error { return model.ErrInvalid }

// refuse is exit 2: invalid, unsupported or refused before admission. msg is safe text.
func refuse(out io.Writer, code string, reason model.ReasonCode, format string, a ...any) error {
	msg := fmt.Sprintf(format, a...)
	writeErrorBody(out, code, reason, msg)
	return &exitError{Code: 2, Msg: msg}
}

// failure maps an error from a dependency. Detail is never echoed: only the class.
func failure(out io.Writer, err error) error {
	reason := model.ReasonOf(err)
	switch {
	case errors.Is(err, model.ErrInvalid), errors.Is(err, model.ErrDenied):
		code := "invalid"
		if errors.Is(err, model.ErrDenied) {
			code = "denied"
		}
		msg := "extract refused before admission (" + code + ")"
		var r *refusal
		if errors.As(err, &r) {
			msg = r.msg
		}
		writeErrorBody(out, code, reason, msg)
		return &exitError{Code: 2, Msg: msg}
	case errors.Is(err, model.ErrNotFound):
		msg := "job or store not found"
		writeErrorBody(out, "not_found", reason, msg)
		return &exitError{Code: 2, Msg: msg}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeErrorBody(out, "interrupted", reason, "")
		return &exitError{Code: 1, Msg: "extract interrupted"}
	}
	writeErrorBody(out, "failed", reason, "")
	return &exitError{Code: 1, Msg: "extract failed"}
}

func readLimited(path string, max int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("not a readable regular file")
	}
	if info.Size() > max {
		return nil, errors.New("file too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open file")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, errors.New("cannot read file")
	}
	return b, nil
}

// readScope parses the scope file: one ID per line.
func readScope(path string) ([]string, error) {
	b, err := readLimited(path, maxScopeFile)
	if err != nil {
		return nil, fmt.Errorf("--scope-file: %w", err)
	}
	if !utf8.Valid(b) {
		return nil, errors.New("--scope-file is not valid UTF-8")
	}
	seen := map[string]bool{}
	var ids []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line != strings.TrimSpace(line) || len(line) > maxScopeIDLen || strings.IndexFunc(line, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return nil, errors.New("--scope-file holds an invalid conversation ID (surrounding space, control character or over 256 bytes)")
		}
		if seen[line] {
			return nil, errors.New("--scope-file holds a duplicate conversation ID")
		}
		seen[line] = true
		if ids = append(ids, line); len(ids) > maxScopeIDs {
			return nil, errors.New("--scope-file holds too many conversation IDs")
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("--scope-file holds no conversation ID")
	}
	return ids, nil
}

// writeReportFile writes b to path atomically with mode 0600.
func writeReportFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".minerva-report-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(name)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(b); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func parseCalls(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("--max-calls must be a positive integer")
	}
	return n, nil
}

func parseUSD(s string) (int64, error) {
	pico, err := pricetable.DecimalUSDToPico(s, false)
	if err != nil || pico <= 0 {
		return 0, errors.New("--max-usd must be a positive plain decimal such as 5 or 1.25 (at most 12 fractional digits)")
	}
	return pico, nil
}

// loadConfig parses --config. The generator (and so the runner profile) comes from the
// injected dependency; relative file names in the config resolve against the config's directory.
func loadConfig(path string, allowHosted bool, d extractDeps) (extractcfg.Parsed, morpheus.Generator, error) {
	raw, err := readLimited(path, maxConfigFile)
	if err != nil {
		return extractcfg.Parsed{}, nil, errors.New("--config: " + err.Error())
	}
	base := filepath.Dir(path)
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	var gen morpheus.Generator
	p, err := extractcfg.Parse(raw, extractcfg.Env{
		ReadFile: func(p string) ([]byte, error) { return readLimited(resolve(p), maxAuxFile) },
		Profile: func(p string) (runner.Profile, error) {
			g, err := d.Generator(resolve(p), allowHosted)
			if err != nil {
				return runner.Profile{}, err
			}
			gen = g
			return g.Profile(), nil
		},
	})
	if err != nil {
		return p, nil, err
	}
	p.RunnerConfig = resolve(p.RunnerConfig)
	return p, gen, nil
}

func loadPrice(path string) (*pricetable.Table, error) {
	raw, err := readLimited(path, maxPriceFile)
	if err != nil {
		return nil, errors.New("--price-table: " + err.Error())
	}
	return pricetable.Parse(raw)
}

func reasonFor(err error) model.ReasonCode { return model.ReasonOf(err) }

// runExtract implements the extract group. args follow the word "extract".
func runExtract(args []string, data string, out, errOut io.Writer, d extractDeps) error {
	if len(args) > 0 && args[0] == "queue" {
		return runExtractQueue(args[1:], data, out)
	}
	batchPrepare := len(args) >= 2 && args[0] == "batch" && args[1] == "prepare"
	if len(args) > 0 && args[0] == "batch" && !batchPrepare {
		return runExtractBatch(args[1:], data, out)
	}
	if batchPrepare {
		args = append([]string{"run"}, args[2:]...)
		d.Generator = offlineBatchGenerator
	}
	if len(args) == 0 {
		return refuse(out, "invalid", "", "missing subcommand; run minerva extract --help")
	}
	if args[0] == "--help" || args[0] == "-h" {
		return writeHelp(out, "extract")
	}
	sub := args[0]
	if sub != "run" && sub != "status" && sub != "resume" {
		return refuse(out, "invalid", "", "unknown extract subcommand; run minerva extract --help")
	}
	name := "extract " + sub
	if batchPrepare {
		name = "extract batch prepare"
	}
	var o commandOptions
	fs := commandFlags(name, &o)
	if perr := fs.Parse(args[1:]); errors.Is(perr, flag.ErrHelp) {
		return writeHelp(out, name)
	} else if perr != nil || fs.NArg() != 0 {
		return refuse(out, "invalid", "", "invalid command arguments; run minerva %s --help", name)
	}

	if batchPrepare && (o.batchDir == "" || o.batchRequests <= 0 || o.batchRequests > 50000 || o.batchBytes <= 0 || o.batchBytes > 200000000 || o.batchTokens <= 0) {
		return refuse(out, "invalid", "", "batch prepare needs --batch-dir, positive limits and --queued-input-tokens")
	}
	// Unsupported modes first: nothing else matters when the mode cannot run.
	if o.retry || o.retryStale || o.enableReplacement {
		return refuse(out, "unsupported", model.ReasonUnsupportedMode, "--retry, --retry-stale and --enable-replacement are not supported")
	}
	if sub != "status" {
		if o.concurrency < 1 || o.concurrency > 32 {
			return refuse(out, "invalid", "", "--concurrency must be between 1 and 32")
		}
		if o.timeout < 0 {
			return refuse(out, "invalid", "", "--timeout must not be negative")
		}
		if sub == "run" && o.callTimeout <= 0 {
			return refuse(out, "invalid", "", "--call-timeout must be positive")
		}
	}
	for _, p := range [][2]string{{o.space, "space"}, {o.jobID, "job"}} {
		if p[0] == "" && (p[1] == "space" || sub != "run") {
			return refuse(out, "invalid", "", "required option --%s is missing; run minerva %s --help", p[1], name)
		}
	}
	if len(o.space) > 256 {
		return refuse(out, "invalid", "", "space exceeds 256 bytes")
	}
	if o.reportPath != "" {
		if info, err := os.Stat(filepath.Dir(o.reportPath)); err != nil || !info.IsDir() {
			return refuse(out, "invalid", "", "--report: the directory does not exist")
		}
	}

	req := extractRequest{BatchDir: o.batchDir, BatchLimits: morpheus.BatchLimits{Requests: o.batchRequests, FileBytes: o.batchBytes, InputTokens: o.batchTokens}, Command: sub, Space: o.space, JobID: o.jobID, DataDir: data, AllowHosted: o.allowHosted, Concurrency: o.concurrency, LedgerID: o.ledger, CallTimeout: o.callTimeout}
	if sub == "run" {
		for _, p := range [][2]string{{o.scopeFile, "scope-file"}, {o.configPath, "config"}, {o.ledger, "ledger"}} {
			if p[0] == "" {
				return refuse(out, "invalid", "", "required option --%s is missing; run minerva %s --help", p[1], name)
			}
		}
		scope, err := readScope(o.scopeFile)
		if err != nil {
			return refuse(out, "invalid", "", "%v", err)
		}
		req.Scope = scope
	}
	var callsCap, usdCap *int64
	if o.maxCalls != "" {
		n, err := parseCalls(o.maxCalls)
		if err != nil {
			return refuse(out, "invalid", "", "%v", err)
		}
		callsCap = &n
	}
	if o.maxUSD != "" {
		n, err := parseUSD(o.maxUSD)
		if err != nil {
			return refuse(out, "invalid", "", "%v", err)
		}
		usdCap = &n
	}
	if callsCap != nil && usdCap != nil {
		return refuse(out, "invalid", "", "--max-calls and --max-usd are mutually exclusive")
	}

	if sub != "status" {
		if o.configPath == "" && (callsCap != nil || usdCap != nil) {
			return refuse(out, "invalid", "", "--max-calls/--max-usd on resume need --config to name the budget mode")
		}
		if o.configPath != "" {
			cfg, gen, err := loadConfig(o.configPath, o.allowHosted, d)
			if err != nil {
				return refuse(out, "invalid", reasonFor(err), "invalid --config: %v", err)
			}
			req.Config, req.Generator = &cfg, gen
			b := model.BudgetLimits{Mode: cfg.Budget.Mode, MaxCallsPerWork: cfg.Budget.MaxCallsPerWork, MaxUnknownAttempts: cfg.Budget.MaxUnknownAttempts}
			switch cfg.Budget.Mode {
			case model.BudgetSubscription:
				if usdCap != nil || o.priceTable != "" {
					return refuse(out, "invalid", "", "a subscription budget takes --max-calls and no --max-usd or --price-table")
				}
				if callsCap == nil && sub == "run" {
					return refuse(out, "invalid", "", "a subscription budget needs --max-calls")
				}
				b.MaxCalls = callsCap
			case model.BudgetMetered:
				if callsCap != nil {
					return refuse(out, "invalid", "", "a metered budget takes --max-usd and no --max-calls")
				}
				if sub == "run" && (usdCap == nil || o.priceTable == "") {
					return refuse(out, "invalid", "", "a metered budget needs --max-usd and --price-table")
				}
				b.MaxMeteredPico = usdCap
			}
			if sub == "run" || callsCap != nil || usdCap != nil {
				if err := b.Validate(); err != nil {
					return refuse(out, "invalid", "", "invalid budget: %v", err)
				}
			}
			// an explicit config always carries its budget pins; resume compares them
			req.Budget = &b
			if o.priceTable != "" {
				pt, err := loadPrice(o.priceTable)
				if err != nil {
					return refuse(out, "invalid", "", "%v", err)
				}
				// The pinned reserve must cover the request limits this config will send.
				if _, err := pt.Reserve(cfg.Config.RunnerProfile, runner.Request{Limits: cfg.Template.Limits}); err != nil {
					return refuse(out, "invalid", model.ReasonBudgetUnknown, "the price table has no reserve for the config's runner profile and request limits")
				}
				req.Price = pt
			}
		} else if o.priceTable != "" {
			pt, err := loadPrice(o.priceTable)
			if err != nil {
				return refuse(out, "invalid", "", "%v", err)
			}
			req.Price = pt
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	req.Now = d.Now()
	if batchPrepare {
		if req.Config.Config.RunnerProfile.Kind != "openai-batch" || req.Price == nil {
			return refuse(out, "invalid", "", "batch prepare requires an openai-batch profile and --price-table")
		}
		sum, err := d.BatchPrepare(ctx, req)
		if err != nil {
			return failure(out, err)
		}
		return json.NewEncoder(out).Encode(sum)
	}
	var rep report.Report
	var err error
	if sub == "status" {
		rep, err = d.Status(ctx, req)
	} else {
		rep, err = d.Run(ctx, req, errOut)
	}
	if err != nil {
		return failure(out, err)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		return failure(out, err)
	}
	b = append(b, '\n')
	if o.reportPath != "" {
		if err := writeReportFile(o.reportPath, b); err != nil {
			return failure(out, errors.New("cannot write --report"))
		}
	}
	if _, err := out.Write(b); err != nil {
		return err
	}
	if len(rep.Holes) > 0 {
		return &exitError{Code: 3, Msg: fmt.Sprintf("extract finished with %d hole(s); see the report", len(rep.Holes))}
	}
	return nil
}
