// Command minerva-e1 runs experiment E1 tooling: export-json, extract and summary.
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

	"aluna/minerva/experiments/e1/extract"
)

const usage = `usage: minerva-e1 <command> [flags]   (try: minerva-e1 --help)
`

const rootHelp = `minerva-e1 - tooling for experiment E1 (memory record format): export, extraction, summary.

Usage:
  minerva-e1 export-json --in FILE --out DIR --snapshot-id ID [--suite e1-synth|e1-real]
  minerva-e1 extract --export DIR --run DIR --freeze FILE --arm A|B [flags]
  minerva-e1 summary --run DIR
  minerva-e1 --help | -h        print this help (every command also accepts --help and -h)

Privacy: commands print counts, hashes and identifiers only, never conversation or record
text. Only 'extract' can contact a model service, and only a hosted one with --allow-hosted.
Unknown flags and extra positional arguments are errors and nothing is read or written
before they are rejected. Exit status is 0 on success and 1 on any error.
`

const exportHelp = `minerva-e1 export-json - build an e1-export/1 directory from a JSON conversation file.

Usage:
  minerva-e1 export-json --in FILE --out DIR --snapshot-id ID [--suite e1-synth|e1-real]

Flags:
  --in FILE         one conversation object or a JSON list; each has conversation_id, context_id,
                    optional family_id (default: context_id) and events[{event_id, role, speaker,
                    time, text, optional event/revision/part_index}] (required)
  --out DIR         new or empty output directory (required; an existing export is never overwritten)
  --snapshot-id ID  snapshot name stored in the manifest (required)
  --suite NAME      e1-synth (default) or e1-real

One segment is written per conversation; its wire input follows the frozen input format.
Files are created with mode 0600 and directories 0700. Output (stdout): a JSON object with
the numbers of contexts and segments and the source snapshot hash. Example:
  minerva-e1 export-json --in conv-02.json --out /tmp/ex --snapshot-id synth-1
`

const extractHelp = `minerva-e1 extract - run or resume extraction of one arm over an export.

Usage:
  minerva-e1 extract --export DIR --run DIR --freeze FILE --arm A|B
                     [--allow-hosted] [--concurrency N] [--run-id ID] [--retry-nonretryable]

Flags:
  --export DIR          verified e1-export/1 directory (required)
  --run DIR             run directory (required); created on first use, then resumed. The run
                        descriptor RUN.json is immutable: any difference in freeze, export, arm
                        or schedule makes a resume fail
  --freeze FILE         e1-freeze/1 file pinning settings, prompts, schema, price table, limits,
                        attempt policy, replication schedule and budget (required)
  --arm A|B             prompt arm (required)
  --allow-hosted        permit a settings file that sends conversation text to a remote service
                        (default: refused)
  --concurrency N       parallel model calls (default 1)
  --run-id ID           override the derived run id (first run only)
  --retry-nonretryable  on resume, retry tasks whose last attempt failed non-retryably (e.g.
                        HTTP 400); recorded in diagnostics.jsonl. Attempts still count.

Budget: every metered call reserves its worst-case cost in the shared ledger before it is
dispatched and is refused when settled + open reservations + new would exceed the ceiling;
unknown outcomes keep their reservation. Backends whose kind ends in "-cli" use subscription
billing: no USD reservation, calls are counted, and limits.max_output_tokens is not sent (CLIs cannot enforce it). A ledger write failure stops the run after
the model result was recorded. Retries after 408/409/429/5xx, transport or unknown outcomes
back off 10s, 30s, 90s (interruptible); other 4xx are not retried.

Output (stdout): JSON counts of tasks, attempts and outcomes. No record text is printed.
Exit status 1 if the run stopped early (error, budget, cancellation).
`

const summaryHelp = `minerva-e1 summary - describe a run directory (read-only).

Usage:
  minerva-e1 summary --run DIR

Flags:
  --run DIR   run directory containing RUN.json and journal.jsonl (required)

Output (stdout, JSON): tasks scheduled and accepted, attempts by status and by error code and
HTTP status, admitted/rejected records by reason, flags, token usage known/unknown, known USD
cost with the count of unknown costs per provider, subscription calls, accounting errors and
retry counts. It verifies every accepted result bundle and counts defects. It prints no
record text and writes nothing.
`

func isHelp(a string) bool { return a == "-h" || a == "--help" }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "minerva-e1:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if isHelp(args[0]) {
		_, err := io.WriteString(out, rootHelp)
		return err
	}
	helps := map[string]string{"export-json": exportHelp, "extract": extractHelp, "summary": summaryHelp}
	if h, ok := helps[args[0]]; ok {
		for _, a := range args[1:] {
			if isHelp(a) {
				_, err := io.WriteString(out, h)
				return err
			}
		}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	switch args[0] {
	case "export-json":
		in, dir := fs.String("in", "", ""), fs.String("out", "", "")
		snap, suite := fs.String("snapshot-id", "", ""), fs.String("suite", "", "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *in == "" || *dir == "" || *snap == "" {
			return errors.New(usage)
		}
		m, err := extract.ExportJSON(extract.ExportJSONOptions{InPath: *in, OutDir: *dir, SnapshotID: *snap, Suite: *suite})
		if err != nil {
			return err
		}
		n := 0
		for _, c := range m.Contexts {
			n += len(c.Segments)
		}
		return encode(out, map[string]any{"contexts": len(m.Contexts), "segments": n, "source_snapshot_sha256": m.SourceSnapshotSHA256})
	case "extract":
		exp, runDir, fz := fs.String("export", "", ""), fs.String("run", "", ""), fs.String("freeze", "", "")
		arm, runID := fs.String("arm", "", ""), fs.String("run-id", "", "")
		hosted := fs.Bool("allow-hosted", false, "")
		retry := fs.Bool("retry-nonretryable", false, "")
		conc := fs.Int("concurrency", 1, "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *exp == "" || *runDir == "" || *fz == "" || *arm == "" {
			return errors.New(usage)
		}
		rep, err := extract.Run(ctx, extract.Options{ExportDir: *exp, RunDir: *runDir, FreezePath: *fz, Arm: *arm,
			AllowHosted: *hosted, Concurrency: *conc, RunID: *runID, RetryNonRetryable: *retry})
		if rep != nil {
			if eerr := encode(out, rep); eerr != nil {
				return eerr
			}
		}
		return err
	case "summary":
		runDir := fs.String("run", "", "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *runDir == "" {
			return errors.New(usage)
		}
		s, err := extract.Summarize(*runDir)
		if err != nil {
			return err
		}
		return encode(out, s)
	}
	return errors.New(usage)
}

func encode(w io.Writer, v any) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(v)
}
