package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"aluna/minerva/projection"
)

// sourceFlags registers flags shared by execution and help for this command group.
func sourceFlags(name string, f *flag.FlagSet, o *commandOptions) {
	switch name {
	case "source project":
		f.StringVar(&o.snapshot, "snapshot", "", "Minerva snapshot DB file; opened read-only and immutable after the sha256 check (required)")
		f.StringVar(&o.expectSnapshotSHA, "expect-snapshot-sha", "", "expected sha256 (64 hex) of the snapshot file (required)")
		f.StringVar(&o.scopeFile, "scope-file", "", "UTF-8 file, one conversation ID per LF-terminated line, no duplicates (required)")
		f.StringVar(&o.splitName, "split", "", "dev, cal or eval; names the projection and its namespace (required)")
		f.StringVar(&o.zone, "time-zone", "", "IANA zone of the time binding, e.g. Europe/Moscow (required)")
		f.StringVar(&o.namespace, "namespace", "", "optional: must equal the computed g3/<split>/<snap12>/<scope12>/<bind12>")
		f.StringVar(&o.outDir, "out", "", "NEW store directory; an existing path, even empty, is refused (required)")
		f.StringVar(&o.manifestOut, "manifest-out", "", "optional NEW file for the canonical projection manifest; an existing file is refused")
	case "source project verify":
		f.StringVar(&o.storeDir, "store", "", "projected store directory (baseline or execution copy) (required)")
		f.StringVar(&o.manifestPath, "manifest", "", "projection manifest JSON (required)")
		f.StringVar(&o.snapshot, "snapshot", "", "optional: re-read the scoped conversations in this snapshot and compare")
		f.StringVar(&o.expectSnapshotSHA, "expect-snapshot-sha", "", "with --snapshot: expected sha256; default the manifest's")
		f.StringVar(&o.scopeFile, "scope-file", "", "optional: scope file whose canonical hash must equal the manifest's")
	case "source scope":
		f.StringVar(&o.splitManifest, "split-manifest", "", "private split manifest JSON (families[].split, families[].conversation_ids) (required)")
		f.StringVar(&o.outDir, "out-dir", "", "directory for <split>.ids files; created 0700, existing files refused (required)")
		f.StringVar(&o.splitsCSV, "splits", "dev,cal,eval", "comma-separated splits to write")
		f.StringVar(&o.expectCSV, "expect", "", "optional expected conversation counts, e.g. dev=40,cal=34")
	}
}

func parseExpect(csv string) (map[string]int, error) {
	m := map[string]int{}
	if strings.TrimSpace(csv) == "" {
		return m, nil
	}
	for _, kv := range strings.Split(csv, ",") {
		k, v, ok := strings.Cut(kv, "=")
		n, err := strconv.Atoi(v)
		if !ok || k == "" || err != nil || n < 0 {
			return nil, errors.New("--expect must look like dev=40,cal=34")
		}
		m[k] = n
	}
	return m, nil
}

// runSource runs the stateless G3 projection commands. Errors carry codes, never content.
func runSource(ctx context.Context, out io.Writer, name string, o commandOptions) error {
	switch name {
	case "source project":
		m, err := projection.Project(ctx, projection.Request{SnapshotPath: o.snapshot, ExpectSnapshotSHA: o.expectSnapshotSHA, ScopeFile: o.scopeFile,
			OutDir: o.outDir, ManifestOut: o.manifestOut, Split: o.splitName, Zone: o.zone, Namespace: o.namespace})
		if err != nil {
			return sourceError(err)
		}
		b, err := m.CanonicalJSON()
		if err != nil {
			return errors.New("cannot encode manifest")
		}
		_, err = out.Write(b)
		return err
	case "source project verify":
		rep, err := projection.Verify(ctx, projection.VerifyRequest{StoreDir: o.storeDir, ManifestPath: o.manifestPath, SnapshotPath: o.snapshot,
			ExpectSnapshotSHA: o.expectSnapshotSHA, ScopeFile: o.scopeFile})
		if err != nil {
			return sourceError(err)
		}
		return encode(out, rep)
	case "source scope":
		exp, _ := parseExpect(o.expectCSV)
		var splits []string
		for _, s := range strings.Split(o.splitsCSV, ",") {
			if s = strings.TrimSpace(s); s != "" {
				splits = append(splits, s)
			}
		}
		rep, err := projection.GenerateScopes(ctx, projection.ScopeRequest{SplitManifest: o.splitManifest, OutDir: o.outDir, Splits: splits, Expect: exp})
		if err != nil {
			return sourceError(err)
		}
		return encode(out, rep)
	}
	return fmt.Errorf("unknown source command")
}

// sourceError keeps coded refusals and hides everything else behind a generic message.
func sourceError(err error) error {
	if c := projection.Code(err); c != "" {
		return errors.New("refused: " + c)
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("canceled")
	}
	return errors.New("source projection failed (storage error; no content shown)")
}
