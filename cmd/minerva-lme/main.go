// Command minerva-lme is the no-model LongMemEval-S importer: audit, select and import.
// It prints counts and hashes only, never dataset text, ids, labels or answers.
package main

import (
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

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/longmemeval"
)

const usage = `usage:
  minerva-lme audit  --dataset FILE --root DIR
  minerva-lme select --dataset FILE --root DIR [--seed ` + longmemeval.PilotSeed + `]
  minerva-lme import --dataset FILE --root DIR [--secret-file PATH] [--allow-empty-turns]
Root layout: DIR/public (per-case exports, questions, manifest, audit) and DIR/private (secret,
evaluation map, sample plan, evaluator audit). No command calls a model.`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dataset, root := fs.String("dataset", "", ""), fs.String("root", "", "")
	allowEmpty := fs.Bool("allow-empty-turns", false, "")
	seed, secretFile := fs.String("seed", longmemeval.PilotSeed, ""), fs.String("secret-file", "", "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *dataset == "" || *root == "" {
		return errors.New(usage)
	}
	switch args[0] {
	case "audit":
		return cmdAudit(*dataset, *root, out)
	case "select":
		return cmdSelect(*dataset, *root, *seed, out)
	case "import":
		return cmdImport(ctx, *dataset, *root, *secretFile, *allowEmpty, out)
	}
	return errors.New(usage)
}

func stream(path string, fn func(int, longmemeval.RawItem) error) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sha, err := longmemeval.StreamDataset(f, fn)
	if err != nil {
		return "", err
	}
	if sha != longmemeval.PinnedDataset.SHA256 {
		return "", fmt.Errorf("dataset sha256 %s differs from the pinned %s", sha, longmemeval.PinnedDataset.SHA256)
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

func cmdAudit(dataset, root string, out io.Writer) error {
	au := longmemeval.NewAuditor()
	sha, err := stream(dataset, func(_ int, it longmemeval.RawItem) error { au.Add(it); return nil })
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

func cmdSelect(dataset, root, seed string, out io.Writer) error {
	var metas []longmemeval.Meta
	sha, err := stream(dataset, func(_ int, it longmemeval.RawItem) error {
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

func cmdImport(ctx context.Context, dataset, root, secretFile string, allowEmpty bool, out io.Writer) error {
	raw, err := os.ReadFile(filepath.Join(root, longmemeval.PrivateDir, longmemeval.PlanFile))
	if err != nil {
		return fmt.Errorf("sample plan (run select first): %w", err)
	}
	var plan longmemeval.SamplePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return err
	}
	if err := plan.Validate(); err != nil {
		return err
	}
	want := map[string]bool{}
	for _, id := range append(append([]string{}, plan.PilotIDs...), plan.DevIDs...) {
		want[id] = true
	}
	var items []longmemeval.RawItem
	if _, err := stream(dataset, func(_ int, it longmemeval.RawItem) error {
		if want[it.QuestionID] {
			items = append(items, it)
		}
		return nil
	}); err != nil {
		return err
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
	if err := longmemeval.ImportAll(ctx, longmemeval.ImportOptions{Items: items, Secret: secret, Root: root, Dataset: longmemeval.PinnedDataset, AllowEmptyTurns: allowEmpty}); err != nil {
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
		"sample_sha256": m.SampleSHA256, "params_sha256": m.ParamsSHA256})
}
