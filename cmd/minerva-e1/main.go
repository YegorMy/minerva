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

const usage = `usage:
  minerva-e1 export-json --in conversations.json --out DIR --snapshot-id ID [--suite e1-synth|e1-real]
  minerva-e1 extract --export DIR --run DIR --freeze FREEZE.json --arm A|B [--allow-hosted] [--concurrency N] [--run-id ID]
  minerva-e1 summary --run DIR
`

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
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	switch args[0] {
	case "export-json":
		in, dir := fs.String("in", "", ""), fs.String("out", "", "")
		snap, suite := fs.String("snapshot-id", "", ""), fs.String("suite", "", "")
		if err := fs.Parse(args[1:]); err != nil || *in == "" || *dir == "" || *snap == "" {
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
		conc := fs.Int("concurrency", 1, "")
		if err := fs.Parse(args[1:]); err != nil || *exp == "" || *runDir == "" || *fz == "" || *arm == "" {
			return errors.New(usage)
		}
		rep, err := extract.Run(ctx, extract.Options{ExportDir: *exp, RunDir: *runDir, FreezePath: *fz, Arm: *arm,
			AllowHosted: *hosted, Concurrency: *conc, RunID: *runID})
		if rep != nil {
			if eerr := encode(out, rep); eerr != nil {
				return eerr
			}
		}
		return err
	case "summary":
		runDir := fs.String("run", "", "")
		if err := fs.Parse(args[1:]); err != nil || *runDir == "" {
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
