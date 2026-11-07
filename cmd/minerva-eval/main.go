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
)

const help = `Usage: minerva-eval --suite MANIFEST --output NEW_DIRECTORY [--revision SHA] [--silent]

Run the Minerva M0a source contracts and the B0 literal FTS baseline.

Flags:
  --suite PATH      Required synthetic suite manifest. Relative corpus/case paths
                    are confined to its directory; corpus SHA-256 values must match.
  --output PATH     Required new report directory (parent must exist).
                    Existing paths are refused; reports contain IDs, not quotes.
  --revision VALUE  Code revision recorded in the report; default: build VCS
                    metadata, or "unknown". An explicit value is caller-supplied.
  --silent          Suppress per-case progress on stderr (default: false).
  --help, -h        Show this help without opening inputs or creating files.

Example (from the minerva module):
  go run ./cmd/minerva-eval --suite testdata/eval/m0a/manifest.json --output /tmp/minerva-m0a-run

Outputs: manifest.json, cases.jsonl, report.md in the new private directory;
one JSON summary on stdout, progress/errors on stderr. A write failure may leave
an incomplete report directory. Exit 0: completed contracts and measurements;
1: failed/incomplete contract or execution/write error; 2: invalid invocation/suite.
B0 misses remain measurements and do not make the command fail.

Limits: synthetic ChatGPT JSON only; no models or network; 32 corpora maximum,
16 MiB per corpus, 4 MiB per metadata file, 1000 cases, 1..100 search results.
Each case creates and removes its own temporary stores. Lifecycle cases delete,
rebuild and restore only those stores. No existing database path is accepted.
Do not mark private exports as synthetic. This runner cannot detect personal data.
M0a measures source behavior only, not multilingual recall or answering quality.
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
	silent := fs.Bool("silent", false, "")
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
	opts := eval.Options{CodeRevision: *revision}
	if !*silent {
		completed := 0
		opts.Observe = func(r eval.Result) {
			completed++
			fmt.Fprintf(errOut, "%d/%d %s: %s\n", completed, len(suite.Cases), r.CaseID, r.Outcome)
		}
	}
	report := eval.Run(ctx, suite, opts)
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
