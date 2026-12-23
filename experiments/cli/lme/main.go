// Command minerva-lab lme is the no-model LongMemEval-S importer: audit, select and import.
// It prints counts and hashes only, never dataset text, ids, labels or answers.
package lme

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/YegorMy/minerva/experiments/cli/clihelp"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/experiments/longmemeval"
)

const usageRoot = `minerva-lab lme - no-model LongMemEval-S (cleaned) importer.

Usage:
  minerva-lab lme audit  --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX]
  minerva-lab lme select --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX] [--seed SEED]
  minerva-lab lme import --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX] [--secret-file PATH] [--allow-empty-turns] [--recover]
  minerva-lab lme dev --config FILE --dry-run | --allow-hosted   (M4b development; see "minerva-lab lme dev --help")
  minerva-lab lme help | -h | --help

Run "minerva-lab lme <command> --help" for one command. Audit/select/import are offline.
Model execution requires an explicit opt-in. Help does no file IO.

Pinned dataset: ` + "xiaowu0162/longmemeval-cleaned" + ` revision 98d7416c24c778c2fee6e6f3006e7a073259d48f,
longmemeval_s_cleaned.json, sha256 d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442.
The default variant is s. --variant m reads longmemeval_m_cleaned.json from the same revision and
requires --dataset-sha256 (the expected sha256 of that file); the file is refused on any mismatch.
The variant is recorded in the manifest as dataset.file. All three commands must use the same
variant and sha256.

Root layout: DIR/public (cases/<case>/{sources.json,export/}, questions.jsonl, manifest.json,
audit.json) is model-visible; DIR/private (id-secret.hex, private-map.jsonl, sample-plan.json,
audit-private.json) is evaluator-only. Outputs are immutable: existing files are never overwritten.
`

const usageAudit = `minerva-lab lme audit --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX]

Streams the dataset and writes DIR/public/audit.json (counts only, no labels) and
DIR/private/audit-private.json (adds type/abstention/answer-type distributions, evidence counts and
anomaly messages). Prints the public audit. Exits non-zero when blocking anomalies exist.
Example: minerva-lab lme audit --dataset raw/longmemeval_s_cleaned.json --root lme-v1
Variant: --variant s (default, pinned sha256) or m (needs --dataset-sha256; see "minerva-lab lme --help").
`

const usageSelect = `minerva-lab lme select --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX] [--seed SEED]

Selects pilot50 (44 answerable + 6 abstention) and dev3 from question id, type and abstention flag
only, and writes DIR/private/sample-plan.json. Default seed ` + longmemeval.PilotSeed + ` (import accepts only
this seed). Prints seed and list hashes.
Example: minerva-lab lme select --dataset raw/longmemeval_s_cleaned.json --root lme-v1
`

const usageImport = `minerva-lab lme import --dataset FILE --root DIR [--variant s|m] [--dataset-sha256 HEX] [--secret-file PATH] [--allow-empty-turns] [--recover]

Verifies DIR/private/sample-plan.json against the dataset (schema, hashes, recomputed selection),
imports exactly its pilot and dev questions into per-case Minerva stores, builds per-case
e1-export/1, audits the round trip, then publishes private map, cases, questions and finally the
manifest (the commit marker). Any failure rolls back. The ID secret defaults to
DIR/private/id-secret.hex and is created on first use, never overwritten.
  --allow-empty-turns  keep content=="" turns in sources/private map and omit them from the store
                       (default: error). Whitespace is never trimmed.
  --recover            remove leftovers of an interrupted publication (entries without manifest)
Example: minerva-lab lme import --dataset raw/longmemeval_s_cleaned.json --root lme-v1 --allow-empty-turns
`

var errUsage = errors.New("invalid arguments; run \"minerva-lab lme --help\"")

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if err := run(context.Background(), args, stdout); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func isHelp(a string) bool { return clihelp.Is(a) || a == "-help" || a == "help" }

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	if isHelp(args[0]) {
		_, err := io.WriteString(out, usageRoot)
		return err
	}
	if args[0] == "dev" {
		return runDev(ctx, args[1:], out, os.Stderr)
	}
	helps := map[string]string{"audit": usageAudit, "select": usageSelect, "import": usageImport}
	h, known := helps[args[0]]
	if !known {
		return fmt.Errorf("unknown command %q; run \"minerva-lab lme --help\"", args[0])
	}
	for _, a := range args[1:] {
		if a == "-h" || a == "--help" || a == "-help" {
			_, err := io.WriteString(out, h)
			return err
		}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dataset, root := fs.String("dataset", "", ""), fs.String("root", "", "")
	allowEmpty, recoverFlag := fs.Bool("allow-empty-turns", false, ""), fs.Bool("recover", false, "")
	seed, secretFile := fs.String("seed", longmemeval.PilotSeed, ""), fs.String("secret-file", "", "")
	variant, datasetSHA := fs.String("variant", "s", ""), fs.String("dataset-sha256", "", "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *dataset == "" || *root == "" {
		return errUsage
	}
	pin, err := longmemeval.DatasetPinFor(*variant, *datasetSHA)
	if err != nil {
		return err
	}
	switch args[0] {
	case "audit":
		return cmdAudit(*dataset, pin, *root, out)
	case "select":
		return cmdSelect(*dataset, pin, *root, *seed, out)
	default:
		return cmdImport(ctx, *dataset, pin, *root, *secretFile, *allowEmpty, out, func(o *longmemeval.ImportOptions) { o.Recover = *recoverFlag })
	}
}

func stream(path string, pin longmemeval.DatasetPin, fn func(int, longmemeval.RawItem) error) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sha, err := longmemeval.StreamDataset(f, fn)
	if err != nil {
		return "", err
	}
	if sha != pin.SHA256 {
		return "", fmt.Errorf("dataset sha256 %s differs from the pinned %s", sha, pin.SHA256)
	}
	return sha, nil
}

func write(path string, v any) error {
	b, err := longmemeval.MarshalIndented(v)
	if err != nil {
		return err
	}
	return artifact.WriteFileSync(path, b)
}

func headline(out io.Writer, v any) error {
	b, err := longmemeval.MarshalIndented(v)
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	return err
}

func cmdAudit(dataset string, pin longmemeval.DatasetPin, root string, out io.Writer) error {
	au := longmemeval.NewAuditor()
	sha, err := stream(dataset, pin, func(_ int, it longmemeval.RawItem) error { au.Add(it); return nil })
	if err != nil {
		return err
	}
	a := au.Finish(sha)
	if err := write(filepath.Join(root, longmemeval.PrivateDir, longmemeval.PrivateAudit), a); err != nil {
		return err
	}
	if err := write(filepath.Join(root, longmemeval.PublicDir, longmemeval.PublicAuditFile), a.Public()); err != nil {
		return err
	}
	if err := headline(out, a.Public()); err != nil {
		return err
	}
	if a.ErrorCount > 0 {
		return fmt.Errorf("audit found %d blocking anomalies (see the private audit file)", a.ErrorCount)
	}
	return nil
}

func cmdSelect(dataset string, pin longmemeval.DatasetPin, root, seed string, out io.Writer) error {
	var metas []longmemeval.Meta
	sha, err := stream(dataset, pin, func(_ int, it longmemeval.RawItem) error {
		metas = append(metas, longmemeval.Meta{ID: it.QuestionID, Type: it.QuestionType, Abstention: it.IsAbstention()})
		return nil
	})
	if err != nil {
		return err
	}
	plan, err := longmemeval.Select(metas, seed, sha)
	if err != nil {
		return err
	}
	if err := write(filepath.Join(root, longmemeval.PrivateDir, longmemeval.PlanFile), plan); err != nil {
		return err
	}
	return headline(out, map[string]any{"seed": plan.Seed, "method_sha256": plan.MethodSHA256, "pilot_sha256": plan.PilotSHA256,
		"dev_sha256": plan.DevSHA256, "pilot": len(plan.PilotIDs), "dev": len(plan.DevIDs)})
}

func loadSecret(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil {
		s, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(s) != 32 {
			return nil, errors.New("secret file must hold 64 hex characters")
		}
		return s, nil
	}
	s := make([]byte, 32)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	return s, artifact.WriteFileSync(path, []byte(hex.EncodeToString(s)+"\n"))
}

func cmdImport(ctx context.Context, dataset string, pin longmemeval.DatasetPin, root, secretFile string, allowEmpty bool, out io.Writer, opts ...func(*longmemeval.ImportOptions)) error {
	planPath := filepath.Join(root, longmemeval.PrivateDir, longmemeval.PlanFile)
	raw, err := os.ReadFile(planPath)
	if err != nil {
		return fmt.Errorf("sample plan (run select first): %w", err)
	}
	var plan longmemeval.SamplePlan
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return fmt.Errorf("sample plan: %w", err)
	}
	want := map[string]bool{}
	for _, id := range append(append([]string{}, plan.PilotIDs...), plan.DevIDs...) {
		want[id] = true
	}
	var items []longmemeval.RawItem
	var metas []longmemeval.Meta
	sha, err := stream(dataset, pin, func(_ int, it longmemeval.RawItem) error {
		metas = append(metas, longmemeval.Meta{ID: it.QuestionID, Type: it.QuestionType, Abstention: it.IsAbstention()})
		if want[it.QuestionID] {
			items = append(items, it)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The plan is verified in full before any secret or store is written.
	if err := longmemeval.VerifyPlan(plan, metas, sha); err != nil {
		return fmt.Errorf("sample plan rejected: %w", err)
	}
	if len(items) != len(want) {
		return fmt.Errorf("found %d of %d planned questions", len(items), len(want))
	}
	if secretFile == "" {
		secretFile = filepath.Join(root, longmemeval.PrivateDir, longmemeval.SecretFile)
	}
	secret, err := loadSecret(secretFile)
	if err != nil {
		return err
	}
	pi := &longmemeval.PlanInput{PilotIDs: plan.PilotIDs, DevIDs: plan.DevIDs, Binding: longmemeval.PlanBinding{
		PlanSHA256: artifact.SHA256Hex(raw), Seed: plan.Seed, MethodSHA256: plan.MethodSHA256,
		PilotSHA256: plan.PilotSHA256, DevSHA256: plan.DevSHA256}}
	imp := longmemeval.ImportOptions{Items: items, Secret: secret, Root: root,
		Dataset: pin, AllowEmptyTurns: allowEmpty, Plan: pi}
	for _, f := range opts {
		f(&imp)
	}
	if err := longmemeval.ImportAll(ctx, imp); err != nil {
		return err
	}
	mraw, err := os.ReadFile(filepath.Join(root, longmemeval.PublicDir, longmemeval.ManifestFile))
	if err != nil {
		return err
	}
	var m longmemeval.Manifest
	if err := json.Unmarshal(mraw, &m); err != nil {
		return err
	}
	segs := 0
	for _, c := range m.Cases {
		segs += c.Segments
	}
	return headline(out, map[string]any{"cases": len(m.Cases), "segments": segs, "manifest_sha256": artifact.SHA256Hex(mraw),
		"sample_sha256": m.SampleSHA256, "params_sha256": m.ParamsSHA256, "plan_file_sha256": m.Sample.PlanSHA256})
}
