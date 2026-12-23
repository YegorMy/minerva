package e1

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/YegorMy/minerva/experiments/cli/clihelp"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/e1/evaluation"
)

const evalHelp = `minerva-lab e1 eval-* - frozen E1 retrieval, answers and blinded manual evaluation.

Usage:
  minerva-lab e1 eval-inspect --manifest FILE
  minerva-lab e1 eval-prepare --manifest FILE --run DIR --extract-a DIR --extract-b DIR [--quiet]
  minerva-lab e1 eval-answer --manifest FILE --run DIR --receipt-sha256 SHA256 [--allow-hosted] [--quiet]
  minerva-lab e1 eval-blind --manifest FILE --run DIR --receipt-sha256 SHA256 --gold FILE --seed FILE --out NEW_DIR
  minerva-lab e1 eval-score --manifest FILE --blind DIR --gold FILE --ratings FILE --out NEW_FILE

All commands accept --help and -h without IO. Paths are explicit; no default data directory.
--manifest pins snapshots, questions, models/settings, executable, schedule and shared budget.
--run is the durable retrieval directory; answers are stored in its answers/ subdirectory.
--receipt-sha256 is the digest retained from eval-prepare; checked before answer or blind.
--extract-a / --extract-b are completed extraction runs (terminal failures remain errors).
--gold is the closed gold file with the manifest's SHA256; never used by retrieval or answer.
--seed is a private 32-byte random file matching blind_seed_sha256; never give it to reviewers.
--ratings is e1-blind-ratings/1 with opaque packet_id, scored|needs_review, correct (bool|null),
  citations_sufficient (must be null), attribution_correct/stale_answer (bool|null), reviewer
  and rationale. Citation contexts are whole source parts for every arm, not exact spans;
  exact citation sufficiency needs a separate audit of the private original refs.
  The file also pins packets_sha256. Missing ratings remain needs_review, never false success.

eval-inspect is offline and read-only: it verifies pins and profiles, not server readiness.
eval-prepare calls only the pinned local embedder/reranker. It sends unit text and queries;
  dense cosine top50, stable ID ties, one rerank, whole-unit memory payload <=8192 bytes.
  Completed rows/indexes are reused. Interrupted local calls become errors; no hidden retry.
eval-answer calls the pinned answerer only with --allow-hosted (default false). It has its own
  work.db and local cap, reserves worst-case cost before dispatch, permits <=3 attempts per task,
  uses 300s timeout and concurrency 2, and accepts the first valid answer. Unknown costs stay
  reserved. Protocol retries are counted separately, never treated as semantic scores.
eval-blind creates a new directory. Share ONLY its review/ directory; owner-map.json, seed,
  manifest and execution files disclose arm identities. Every frozen row stays in the map.
eval-score writes a NEW private report with all rows and the full frozen denominator.

Both model-bearing commands verify executable SHA256 and clean VCS source revision.
eval-prepare prints retrieval_receipt_sha256; retain it with the report as an external
  integrity pin for the completed plan and index vectors (not a cryptographic signature).
Reports print counts/hashes only;
  private answer and gold text go to mode-0600 files. Progress uses stderr; --quiet silences it.
Unknown flags/extra arguments fail before IO. Exit 1 on operational errors; a completed plan
  can contain evaluation errors, reported explicitly in counts. No automatic semantic judge.
Example: minerva-lab e1 eval-inspect --manifest /private/e1/G2.json
`

func runEvaluation(ctx context.Context, args []string, out io.Writer) error {
	known := map[string]bool{"eval-inspect": true, "eval-prepare": true, "eval-answer": true, "eval-blind": true, "eval-score": true}
	if !known[args[0]] {
		return errors.New(usage)
	}
	for _, a := range args[1:] {
		if clihelp.Is(a) {
			_, err := io.WriteString(out, evalHelp)
			return err
		}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	manifest := fs.String("manifest", "", "")
	var dir, a, b, gold, seed, dest, blind, ratings, receipt *string
	var quiet, hosted *bool
	switch args[0] {
	case "eval-prepare":
		dir = fs.String("run", "", "")
		a = fs.String("extract-a", "", "")
		b = fs.String("extract-b", "", "")
		quiet = fs.Bool("quiet", false, "")
	case "eval-answer":
		dir = fs.String("run", "", "")
		receipt = fs.String("receipt-sha256", "", "")
		hosted = fs.Bool("allow-hosted", false, "")
		quiet = fs.Bool("quiet", false, "")
	case "eval-blind":
		dir = fs.String("run", "", "")
		receipt = fs.String("receipt-sha256", "", "")
		gold = fs.String("gold", "", "")
		seed = fs.String("seed", "", "")
		dest = fs.String("out", "", "")
	case "eval-score":
		blind = fs.String("blind", "", "")
		gold = fs.String("gold", "", "")
		ratings = fs.String("ratings", "", "")
		dest = fs.String("out", "", "")
	}
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *manifest == "" {
		return errors.New(usage)
	}
	for _, p := range []*string{dir, a, b, gold, seed, dest, blind, ratings} {
		if p != nil && *p == "" {
			return errors.New(usage)
		}
	}
	if receipt != nil && !artifact.IsSHA256(*receipt) {
		return errors.New(usage)
	}
	l, err := evaluation.Load(*manifest)
	if err != nil {
		return errors.New("evaluation manifest or pinned input is invalid")
	}
	if args[0] == "eval-prepare" || args[0] == "eval-answer" {
		if err = evaluation.VerifyExecutable(l); err != nil {
			return errors.New("evaluation executable differs from the frozen binary")
		}
	}
	switch args[0] {
	case "eval-inspect":
		return encode(out, map[string]any{"manifest_sha256": l.SHA256, "cases": len(l.Cases), "scheduled": len(l.Manifest.Schedule), "projection_profile_id": l.Manifest.Projection.ID, "embedding_profile_id": l.Manifest.EmbeddingProfile.ID, "reranker_profile_id": l.Manifest.RerankerProfile.ID, "offline_only": true})
	case "eval-prepare":
		o := evaluation.PrepareOptions{RunDir: *dir, ExtractA: *a, ExtractB: *b}
		if !*quiet {
			o.Progress = func(done, total int) { fmt.Fprintf(os.Stderr, "retrieval: %d/%d rows complete\n", done, total) }
		}
		p, e := evaluation.Prepare(ctx, l, o)
		if e != nil {
			return errors.New("evaluation retrieval stopped; inspect private run artifacts")
		}
		counts := map[string]int{}
		for _, r := range p.Rows {
			counts[r.Status]++
		}
		receipt, e := evaluation.ReceiptSHA256(*dir)
		if e != nil {
			return e
		}
		return encode(out, map[string]any{"planned": len(p.Rows), "by_status": counts, "freeze_sha256": p.FreezeSHA256, "retrieval_receipt_sha256": receipt})
	case "eval-answer":
		stop := answerProgress(!*quiet)
		defer stop()
		report, e := evaluation.RunAnswers(ctx, l, *dir, *receipt, *hosted)
		if report != nil {
			if err = encode(out, report); err != nil {
				return err
			}
		}
		if e != nil {
			return fmt.Errorf("evaluation answers stopped: %w", e)
		}
		return nil
	case "eval-blind":
		rows, e := evaluation.ReviewResults(l, *dir, *receipt)
		if e != nil {
			return errors.New("answer results could not be verified")
		}
		r, e := evaluation.WriteBlind(l, rows, *gold, *seed, *dest)
		if e != nil {
			return errors.New("blind packets could not be created; verify private inputs and a new output path")
		}
		return encode(out, r)
	case "eval-score":
		r, e := evaluation.Score(l, *blind, *gold, *ratings)
		if e != nil {
			return errors.New("ratings or private evaluation inputs are invalid")
		}
		raw, e := artifact.Marshal(r)
		if e != nil {
			return e
		}
		if e = artifact.WriteFileSync(*dest, raw); e != nil {
			return e
		}
		return encode(out, map[string]any{"rows": len(r.Rows), "groups": r.Outcomes.Groups, "protocol_errors": r.ProtocolErrors, "report_sha256": artifact.SHA256Hex(raw)})
	}
	return errors.New(usage)
}

func answerProgress(enabled bool) func() {
	if !enabled {
		return func() {}
	}
	start := time.Now()
	done := make(chan struct{})
	joined := make(chan struct{})
	fmt.Fprintln(os.Stderr, "answers: validating and running the frozen schedule")
	go func() {
		defer close(joined)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				fmt.Fprintf(os.Stderr, "answers: elapsed %s\n", time.Since(start).Round(time.Second))
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-joined
		fmt.Fprintf(os.Stderr, "answers: finished after %s\n", time.Since(start).Round(time.Second))
	}
}
