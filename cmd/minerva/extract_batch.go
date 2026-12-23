package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/runner/config"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

// batchFlags registers flags shared by execution and help for this command group.
func batchFlags(name string, f *flag.FlagSet, o *commandOptions) {
	switch name {
	case "extract batch prepare":
		extractFlags("extract run", f, o)
		f.StringVar(&o.batchDir, "batch-dir", "", "private shard directory (required; JSONL contains source text)")
		f.IntVar(&o.batchRequests, "batch-max-requests", 256, "maximum requests per shard (1..50000)")
		f.IntVar(&o.batchBytes, "batch-max-bytes", 16<<20, "maximum JSONL bytes per shard (1..200000000)")
		f.Int64Var(&o.batchTokens, "queued-input-tokens", 0, "available queued input-token quota for this model, after other batches (required)")
	case "extract batch submit", "extract batch poll", "extract batch collect":
		f.StringVar(&o.batchDir, "batch-dir", "", "private prepared shard directory (required)")
		f.StringVar(&o.configPath, "config", "", "pinned extract-config/1 JSON (required)")
		f.StringVar(&o.priceTable, "price-table", "", "pinned Batch price-table JSON (required)")
		f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit remote API access and source upload on submit")
		f.DurationVar(&o.timeout, "timeout", 0, "overall command deadline (0: no overall limit; individual HTTP requests are bounded)")
	}
}

// Offline profile resolution does not read credentials or contact the endpoint.
// The placeholder is never stored in the profile or prepared files.
func batchRunner(path string, hosted, offline bool) (*openaicompat.BatchClient, error) {
	s, err := config.Read(path)
	if err != nil {
		return nil, err
	}
	if s.Provider != config.ProviderOpenAIBatch {
		return nil, model.ErrInvalid
	}
	o := config.Options{AllowHosted: hosted, LookupEnv: runnerEnv.LookupEnv, HTTPClient: runnerEnv.HTTPClient}
	if offline {
		o.AllowHosted = true
		o.LookupEnv = func(string) (string, bool) { return "offline-profile-only", true }
	}
	b, err := config.New(s, o)
	if err != nil {
		return nil, err
	}
	client, ok := b.(*openaicompat.BatchClient)
	if !ok {
		return nil, model.ErrInvalid
	}
	return client, nil
}

func offlineBatchGenerator(path string, _ bool) (morpheus.Generator, error) {
	b, err := batchRunner(path, false, true)
	if err != nil {
		return nil, err
	}
	return morpheus.BackendGenerator(b), nil
}

// batchLeaseTTL covers one long conversation read, which holds the store's single connection
// and so delays the lease heartbeat. Offline batch phases are not interactive.
const batchLeaseTTL = 10 * time.Minute

func prodBatchPrepare(ctx context.Context, req extractRequest) (morpheus.BatchSummary, error) {
	req.LeaseTTL = batchLeaseTTL
	client, err := batchRunner(req.Config.RunnerConfig, false, true)
	if err != nil {
		return morpheus.BatchSummary{}, err
	}
	st, err := openExtractStore(ctx, req.DataDir)
	if err != nil {
		return morpheus.BatchSummary{}, err
	}
	defer st.Close()
	ex, d, err := extractDriver(ctx, st, req)
	if err != nil {
		return morpheus.BatchSummary{}, err
	}
	sum, err := d.Plan(ctx)
	if err != nil {
		return morpheus.BatchSummary{}, err
	}
	if err := sum.Stop(); err != nil {
		return morpheus.BatchSummary{}, err
	}
	b, err := morpheus.NewBatchRun(ex, st, client, req.BatchDir)
	if err != nil {
		return morpheus.BatchSummary{}, err
	}
	return b.Prepare(ctx, sum.JobID, req.BatchLimits)
}

func runExtractBatch(args []string, data string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		return writeHelp(out, "extract batch")
	}
	if len(args) == 0 {
		return refuse(out, "invalid", "", "missing batch phase; run minerva extract batch --help")
	}
	phase := args[0]
	if phase != "submit" && phase != "poll" && phase != "collect" {
		return refuse(out, "invalid", "", "unknown batch phase; run minerva extract batch --help")
	}
	name := "extract batch " + phase
	var o commandOptions
	fs := commandFlags(name, &o)
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return writeHelp(out, name)
	} else if err != nil || fs.NArg() != 0 {
		return refuse(out, "invalid", "", "invalid batch arguments; run minerva %s --help", name)
	}
	if o.batchDir == "" || o.configPath == "" || o.priceTable == "" || o.timeout < 0 {
		return refuse(out, "invalid", "", "batch phase requires --batch-dir, --config and --price-table; --timeout must not be negative")
	}
	// Validate all external inputs and hosted permission before opening the store.
	d := prodExtractDeps()
	cfg, gen, err := loadConfig(o.configPath, o.allowHosted, d)
	if err != nil {
		return failure(out, err)
	}
	client, err := batchRunner(cfg.RunnerConfig, o.allowHosted, false)
	if err != nil {
		return failure(out, err)
	}
	price, err := loadPrice(o.priceTable)
	if err != nil {
		return failure(out, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	if phase == "poll" {
		sum, err := morpheus.PollBatch(ctx, client, o.batchDir, cfg.Config.ID(), price.PriceTableID())
		if err != nil {
			return batchFetchFailure(ctx, out, err)
		}
		return json.NewEncoder(out).Encode(sum)
	}
	if _, err = os.Stat(filepath.Join(data, "minerva.db")); err != nil {
		return refuse(out, "invalid", "", "no existing Minerva database")
	}
	st, err := openExtractStore(ctx, data)
	if err != nil {
		return failure(out, err)
	}
	defer st.Close()
	ex, err := morpheus.New(cliAuth, st, gen, price, nil, morpheus.Config{Owner: "minerva-batch-cli", Template: &cfg.Template, Apply: st, LeaseTTL: batchLeaseTTL})
	if err != nil {
		return failure(out, err)
	}
	b, err := morpheus.NewBatchRun(ex, st, client, o.batchDir)
	if err != nil {
		return failure(out, err)
	}
	var sum morpheus.BatchSummary
	switch phase {
	case "submit":
		sum, err = b.Submit(ctx)
	case "collect":
		sum, err = b.Collect(ctx)
	}
	if err != nil {
		if phase == "collect" {
			return batchFetchFailure(ctx, out, err)
		}
		return failure(out, err)
	}
	return json.NewEncoder(out).Encode(sum)
}

// Only fetches may be retried by the host. Never label an uncertain paid submit
// as retryable: that path must retain its intent and resolve through Find.
func batchFetchFailure(ctx context.Context, out io.Writer, err error) error {
	var be *openaicompat.BatchError
	var ne net.Error
	if ctx.Err() == nil && errors.As(err, &be) && (be.HTTPStatus == 0 || be.HTTPStatus == 408 || be.HTTPStatus == 429 || be.HTTPStatus >= 500 || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.As(err, &ne)) {
		writeErrorBody(out, "batch_fetch_retryable", "", "temporary batch fetch failure; retry the same poll/collect")
		return &exitError{Code: 1, Msg: "temporary batch fetch failure"}
	}
	return failure(out, err)
}
