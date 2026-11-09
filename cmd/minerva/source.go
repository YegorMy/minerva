package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"aluna/minerva/projection"
)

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
