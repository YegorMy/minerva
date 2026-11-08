// minerva-eval runs pinned synthetic checks in temporary Minerva instances.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"

	"aluna/minerva/eval"
	"aluna/minerva/model"
)

const help = `Usage: minerva-eval --suite MANIFEST --output NEW_DIRECTORY [--profile B0|B1|B3-contract] [--revision SHA] [--silent]

Run synthetic source contracts or a paired retrieval experiment.

Retrieval syntax:
  minerva-eval --retrieval --suite MANIFEST --profile B1 --output NEW_DIRECTORY
  minerva-eval --retrieval --suite MANIFEST --profile B3-bge|B3-voyage
    --embedding-config SETTINGS.json --chunks BASELINE/indexes.json --output NEW_DIRECTORY

Flags:
  --suite PATH      Required synthetic suite manifest. Relative corpus/case paths
                    are confined to its directory; corpus SHA-256 values must match.
  --output PATH     Required new report directory (parent must exist).
                    Existing paths are refused; reports contain IDs, not quotes.
  --profile VALUE   B0 (default): literal FTS; B1: literal + normalized lexical;
                    B3-contract: lexical + deterministic fake vectors, no quality score.
  --retrieval       Search-only mode: build each corpus once, then query pinned
                    generations. Requires exact gold spans; default: false.
  --strategy VALUE  Only with --retrieval: hybrid-rrf-v1 (default), dense-only-v1,
                    or dense-identifier-priority-v1. auto-v1 is refused: the
                    evaluation default is fixed across index availability.
                    Dense strategies require B3
                    and have no lexical fallback if vector is unavailable.
                    Identifier-priority promotes at most one span containing ALL
                    pinned identifier tokens (numbers qualify); max 20 candidates
                    and source checks. Token conjunction is not whole-ID equality.
                    A dense-only reference reuses the query vector for diagnostics;
                    its latency is separate. Selected-route failures fail the run.
  --embedding-config PATH
                    Required for real B3-bge/B3-voyage; strict JSON, max 64 KiB.
                    Contains public model metadata and api_key_env NAME, no key.
  --chunks PATH     Baseline indexes.json, required for real B3 profiles, optional
                    for B1/B3-contract retrieval; max 128 MiB. Every digest must match.
  --revision VALUE  Code revision recorded in the report; default: build VCS
                    metadata, or "unknown". An explicit value is caller-supplied.
  --silent          Suppress per-case progress on stderr (default: false).
  --help, -h        Show this help without opening inputs or creating files.

Example (from the minerva module):
  go run ./cmd/minerva-eval --suite testdata/eval/m0a/manifest.json --output /tmp/minerva-m0a-run
  go run ./cmd/minerva-eval --retrieval --profile B3-contract --strategy dense-only-v1 --suite testdata/eval/m0c/manifest.json --output /tmp/minerva-dense-contract

Outputs: manifest.json, cases.jsonl, report.md in the new private directory;
one JSON summary on stdout, progress/errors on stderr. A write failure may leave
an incomplete report directory. Exit 0: completed contracts and measurements;
1: failed/incomplete contract or execution/write error; 2: invalid invocation/suite.
B0/B1 misses remain measurements and do not make the command fail. B3-contract
reports contract checks only; fake vectors do not measure semantic retrieval.

Limits: synthetic ChatGPT JSON only; contract mode has no network; 32 corpora maximum,
16 MiB per corpus, 4 MiB per metadata file, 1000 cases, 1..100 search results.
Contract mode creates and removes temporary stores per case; shared retrieval
does so per corpus. Lifecycle cases delete, rebuild and restore only those stores.
No existing database path is accepted.
Do not mark private exports as synthetic. This runner cannot detect personal data.
B1/B3 profiles use an 8192-unit budget: UTF-8 bytes of serialized hit objects,
excluding the envelope, not model tokens. B0 emits events; B1/B3 emit exact spans.
This is not an answering benchmark. Shared retrieval adds indexes.json containing
complete source chunk manifests. B3-bge calls a loopback oMLX server; B3-voyage
sends corpus chunks and queries to Voyage. No private database path is accepted.
Do not point this runner at private exports or relabel them synthetic.

BGE settings: base_url, model, model_revision (40-hex HF revision), weights_sha256
(64-hex), server_version="0.7.2", optional api_key_env. It uses dense 1024/cosine,
fp16, no prefixes, 4095-rune resource cap, and the verified usage guard <8192.
The checkpoint metadata is caller-supplied, not remotely attested.
Voyage settings: model="voyage-4", optional api_key_env (default VOYAGE_API_KEY).
The official HTTPS endpoint, 1024/float output, query/document input_type and
truncation=false are fixed. Upstream weights are unpinned. Real runs require
explicit --retrieval, a provider config and matching baseline --chunks.
See testdata/eval/m0c/README.md for executable examples.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	revision, modified := "unknown", false
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			revision = s.Value
		}
		if s.Key == "vcs.modified" {
			modified = s.Value == "true"
		}
	}
	if modified && revision != "unknown" {
		revision += "+modified"
	}
	return revision
}

func run(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("minerva-eval", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	suitePath := fs.String("suite", "", "")
	output := fs.String("output", "", "")
	revision := fs.String("revision", buildRevision(), "")
	profile := fs.String("profile", eval.ProfileB0, "")
	silent := fs.Bool("silent", false, "")
	shared := fs.Bool("retrieval", false, "")
	embeddingConfig := fs.String("embedding-config", "", "")
	chunksPath := fs.String("chunks", "", "")
	strategyFlag := fs.String("strategy", "", "")
	var showHelp bool
	fs.BoolVar(&showHelp, "help", false, "")
	fs.BoolVar(&showHelp, "h", false, "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(errOut, "invalid invocation; use --help")
		return 2
	}
	if showHelp {
		fmt.Fprint(out, help)
		return 0
	}
	if fs.NArg() != 0 || *suitePath == "" || *output == "" || *revision == "" {
		fmt.Fprintln(errOut, "--suite and --output are required; use --help")
		return 2
	}
	real := *profile == eval.ProfileB3BGE || *profile == eval.ProfileB3Voyage
	valid := eval.ValidProfile(*profile)
	if *shared {
		valid = eval.ValidRetrievalProfile(*profile)
	}
	if !valid || (!*shared && (*embeddingConfig != "" || *chunksPath != "")) || (real && (!*shared || *embeddingConfig == "" || *chunksPath == "")) || (!real && *embeddingConfig != "") {
		fmt.Fprintln(errOut, "unsupported profile or missing retrieval configuration; use --help")
		return 2
	}
	strategy := model.SearchStrategy(*strategyFlag)
	if strategy == "" {
		strategy = model.StrategyHybridRRFV1
	}
	if !strategy.Concrete() || (!*shared && *strategyFlag != "") || (*profile == eval.ProfileB1 && strategy != model.StrategyHybridRRFV1) {
		fmt.Fprintln(errOut, "unsupported strategy for selected mode/profile; use --help")
		return 2
	}
	if _, err := os.Lstat(*output); !os.IsNotExist(err) {
		fmt.Fprintln(errOut, "output must be a new writable path")
		return 2
	}
	suite, err := eval.Load(ctx, *suitePath)
	if err != nil {
		fmt.Fprintln(errOut, "cannot load synthetic suite:", err)
		if ctx.Err() != nil {
			return 1
		}
		return 2
	}
	opts := eval.Options{CodeRevision: *revision, Profile: *profile}
	if !*silent {
		completed := 0
		opts.Observe = func(r eval.Result) {
			completed++
			fmt.Fprintf(errOut, "%d/%d %s: %s\n", completed, len(suite.Cases), r.CaseID, r.Outcome)
		}
	}
	var report eval.Report
	if *shared {
		if err := writableReportParent(*output); err != nil {
			fmt.Fprintln(errOut, "output parent is not writable")
			return 2
		}
		ro := eval.RetrievalOptions{Profile: *profile, Strategy: strategy, CodeRevision: *revision, Observe: opts.Observe}
		if *chunksPath != "" {
			ro.ExpectedManifests, err = expectedManifests(*chunksPath)
			if err != nil {
				fmt.Fprintln(errOut, "cannot load expected chunk manifests")
				return 2
			}
		}
		if real {
			for _, c := range suite.Cases {
				if ro.ExpectedManifests[c.Corpus] == "" {
					fmt.Fprintln(errOut, "expected chunk manifest missing for corpus")
					return 2
				}
			}
			ro.Embedder, ro.ProviderDetails, err = configuredEmbedder(*profile, *embeddingConfig)
			if err != nil {
				fmt.Fprintln(errOut, "cannot configure embedding provider; check public settings and key environment variable")
				return 2
			}
		}
		report = eval.RunRetrieval(ctx, suite, ro)
	} else {
		report = eval.Run(ctx, suite, opts)
	}
	if err := report.Write(*output); err != nil {
		fmt.Fprintln(errOut, "cannot write report")
		return 1
	}
	summary := struct {
		RunID          string `json:"run_id"`
		Cases          int    `json:"cases"`
		ContractFailed bool   `json:"contract_failed"`
		Output         string `json:"output"`
	}{report.Manifest.RunID, len(report.Cases), report.Failed(), *output}
	if err := json.NewEncoder(out).Encode(summary); err != nil {
		fmt.Fprintln(errOut, "cannot write summary")
		return 1
	}
	if report.Failed() {
		return 1
	}
	return 0
}
