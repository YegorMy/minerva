package g3

import (
	"context"
	"errors"
	"io"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/suite"
	"github.com/YegorMy/minerva/projection"
)

const maxSplitManifestBytes = 32 << 20

// cmdScope is the offline scope gate (E02): the reader union of a split equals the canonical
// split manifest pinned by the data freeze. It writes nothing and prints counts and hashes only.
func cmdScope(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	_, rest, err := subcommand("scope", args, "check")
	if err != nil {
		return err
	}
	f := newFset("scope check", []string{"root", "split", "freeze-sha", "split-manifest"}, nil, nil)
	if err := f.parse(rest, "root", "split", "freeze-sha", "split-manifest"); err != nil {
		return err
	}
	mb, err := readLimited(f.s("split-manifest"), maxSplitManifestBytes, "split manifest")
	if err != nil {
		return err
	}
	want, err := suite.FreezeSplitManifestSHA(f.s("root"), ident.SHA256(f.s("freeze-sha")))
	if err != nil {
		return err
	}
	if ident.HashBytes(mb) != want {
		return ident.Fail(ident.CodeHashMismatch, "split manifest differs from the data freeze")
	}
	bySplit, _, err := projection.SplitScopes(mb)
	if err != nil {
		return err
	}
	ids, ok := bySplit[f.s("split")]
	if !ok {
		return errors.New("scope check: the split manifest has no such split (try --help)")
	}
	l, err := f.suite(ctx)
	if err != nil {
		return err
	}
	if err := l.CheckAgainstSplitIDs(ids); err != nil {
		return err
	}
	out := map[string]any{"split": f.s("split"), "conversations": len(l.SourceScope().Conversations), "denominator": l.Pin.Denominator,
		"split_manifest_sha256": want, "scope_sha256": l.Pin.ScopeSHA, "freeze_sha256": l.Pin.DataFreezeSHA}
	if n := l.ArbiterAccepts(); n > 0 {
		out["arbiter_accepts"] = n
	}
	return emit(stdout, out)
}
