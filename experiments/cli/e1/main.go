// Command minerva-lab e1 runs experiment E1 tooling: export-json, extract and summary.
package e1

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/YegorMy/minerva/experiments/cli/clihelp"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/extract"
	"github.com/YegorMy/minerva/experiments/e1/minervaexport"
	"github.com/YegorMy/minerva/experiments/e1/segment"
)

const usage = `usage: minerva-lab e1 <command> [flags]   (try: minerva-lab e1 --help)
`

const rootHelp = `minerva-lab e1 - tooling for experiment E1 (memory record format): export, extraction, summary.

Usage:
  minerva-lab e1 export-json --in FILE --out DIR --snapshot-id ID [--suite e1-synth|e1-real]
  minerva-lab e1 export-minerva --data DIR --conversations LIST.json --out DIR --snapshot-id ID [--segment-bytes N]
  minerva-lab e1 extract --export DIR --run DIR --freeze FILE --arm A|B [flags]
  minerva-lab e1 summary --run DIR
  minerva-lab e1 eval-inspect|eval-prepare|eval-answer|eval-blind|eval-score --help
  minerva-lab e1 --help | -h        print this help (every command also accepts --help and -h)

Privacy: commands print counts, hashes and identifiers only, never conversation or record
text. 'extract' and 'eval-answer' contact hosted model services only with --allow-hosted;
'eval-prepare' calls the pinned local embedder/reranker. 'eval-inspect' is offline.
Unknown flags and extra positional arguments are errors and nothing is read or written
before they are rejected. Exit status is 0 on success and 1 on any error.
`

const exportHelp = `minerva-lab e1 export-json - build an e1-export/1 directory from a JSON conversation file.

Usage:
  minerva-lab e1 export-json --in FILE --out DIR --snapshot-id ID [--suite e1-synth|e1-real]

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
  minerva-lab e1 export-json --in conv-02.json --out /tmp/ex --snapshot-id synth-1
`

const exportMinervaHelp = `minerva-lab e1 export-minerva - build an e1-real export (segmentation/1) from an imported Minerva store.

Usage:
  minerva-lab e1 export-minerva --data DIR --conversations LIST.json --out DIR --snapshot-id ID [--segment-bytes 16384]

Flags:
  --data DIR            explicit Minerva data directory with imported ChatGPT conversations (required;
                        no default is ever used). It is opened through Minerva's public API; use a
                        copy if the store must not be touched by SQLite housekeeping
  --conversations FILE  JSON array of Minerva conversation ids (required, no repeats)
  --out DIR             new or empty output directory (required)
  --snapshot-id ID      snapshot name stored in the manifest (required)
  --segment-bytes N     wire-byte limit of one segment (default 16384)

Only the current_node path is exported, in source order, with the original role and time:
user/assistant text, string parts of multimodal_text and audio_transcription text. Thoughts,
reasoning recaps, tool/system events and other non-text parts are left out and counted.
Attachments are never put into the text; their number and types go to source-diagnostics.json
(counts only, no text) next to export-manifest.json. The wire format is the frozen
e1-opus-input-format/1; the cutting rules are segmentation/1 (its spec hash is printed).
A conversation with no visible text (empty, attachment-only, no current path) is recorded in the
sidecar with its status and is not exported. A part that cannot be cut so that one rune plus
framing fits the limit is an error and nothing is written.

Privacy: stdout carries counts and hashes only, never conversation text or titles.
Stray arguments and unknown flags are rejected before any file is opened. No network, no model.
`

const extractHelp = `minerva-lab e1 extract - run or resume extraction of one arm over an export.

Usage:
  minerva-lab e1 extract --export DIR --run DIR --freeze FILE --arm A|B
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

Budget: new freezes require financial_protocol="e1-local-budget/1" and omit budget.ledger_path.
Each run has its own work.db and cap; independent runs have independent caps. Every metered
call commits its work and worst-case reservation together before dispatch. Settled + open +
new must fit the local ceiling; unknown outcomes keep their reservation. Backends whose kind
ends in "-cli" count subscription calls without USD, and limits.max_output_tokens is not sent
(CLIs cannot enforce it). Result and accounting commit together; a failed commit stops the run
with that attempt unresolved. Old JSONL runs require their pinned legacy binary; no conversion
or repair is performed. Retries after 408/409/429/5xx, transport or unknown outcomes
back off 10s, 30s, 90s (interruptible); other 4xx are not retried.

Output (stdout): JSON counts of tasks, attempts and outcomes. No record text is printed.
Exit status 1 if the run stopped early (error, budget, cancellation).
`

const summaryHelp = `minerva-lab e1 summary - describe a run directory (read-only).

Usage:
  minerva-lab e1 summary --run DIR

Flags:
  --run DIR   run directory containing RUN.json and journal.jsonl (required)

Output (stdout, JSON): tasks scheduled and accepted, attempts by status and by error code and
HTTP status, admitted/rejected records by reason, flags, token usage known/unknown, known USD
cost with the count of unknown costs per provider, subscription calls, accounting errors and
retry counts. It verifies every accepted result bundle and counts defects. It prints no
record text and writes nothing.
`

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, args, stdout); err != nil {
		fmt.Fprintln(stderr, "minerva-lab e1:", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if clihelp.Is(args[0]) {
		_, err := io.WriteString(out, rootHelp)
		return err
	}
	if strings.HasPrefix(args[0], "eval-") {
		return runEvaluation(ctx, args, out)
	}
	helps := map[string]string{"export-json": exportHelp, "export-minerva": exportMinervaHelp, "extract": extractHelp, "summary": summaryHelp}
	if h, ok := helps[args[0]]; ok {
		for _, a := range args[1:] {
			if clihelp.Is(a) {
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
	case "export-minerva":
		data, list := fs.String("data", "", ""), fs.String("conversations", "", "")
		dir, snap := fs.String("out", "", ""), fs.String("snapshot-id", "", "")
		segBytes := fs.Int("segment-bytes", segment.DefaultSegmentBytes, "")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *data == "" || *list == "" || *dir == "" || *snap == "" || *segBytes <= 0 {
			return errors.New(usage)
		}
		raw, err := artifact.ReadFileLimited(*list, 16<<20)
		if err != nil {
			return err
		}
		var ids []string
		if err := artifact.DecodeStrict(raw, &ids); err != nil {
			return fmt.Errorf("conversation list: %w", err)
		}
		sum, err := minervaexport.Export(ctx, minervaexport.Options{DataDir: *data, Conversations: ids, OutDir: *dir,
			SnapshotID: *snap, SegmentBytes: *segBytes,
			InputFormat: artifact.InputFormat{ID: "e1-opus-input-format/1", SHA256: extract.FrozenInputFormatSHA256}})
		if err != nil {
			return err
		}
		return encode(out, sum)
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
