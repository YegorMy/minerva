package g3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/YegorMy/minerva/projection"
)

// sourceOpts holds the flags of the G3 source projection commands.
type sourceOpts struct {
	snapshot, expectSnapshotSHA, scopeFile, splitName, zone, namespace string
	outDir, manifestOut, storeDir, manifestPath                        string
	splitManifest, splitsCSV, expectCSV                                string
}

type sourceHelpPage struct{ syntax, summary, examples, notes string }

var sourceHelp = map[string]sourceHelpPage{
	"source":                {syntax: "g3 source {project|project verify|scope} [OPTIONS]", summary: "G3 source projection: build deterministic source-only stores from a snapshot and verify them (stateless; no data directory, no network, no model).", examples: "minerva-lab g3 source project --help\nminerva-lab g3 source project verify --help\nminerva-lab g3 source scope --help", notes: "Reads only explicit paths. The snapshot is opened read-only and immutable after its sha256 check and is never modified. Outputs JSON."},
	"source project":        {syntax: "g3 source project --snapshot DB --expect-snapshot-sha HEX64 --scope-file IDS --split dev|cal|eval --time-zone ZONE --out NEW_DIR [--namespace NS] [--manifest-out NEW_FILE]", summary: "Project the scoped conversations of a Minerva snapshot into a NEW empty source-only store and print its canonical manifest.", examples: "minerva-lab g3 source project --snapshot ./minerva.db --expect-snapshot-sha $SHA --scope-file ./dev.ids --split dev --time-zone Europe/Moscow --out ./g3-dev-store --manifest-out ./g3-dev.manifest.json", notes: "Copies, verbatim and without a model, only the CURRENT revision (with its original number) of every event on the active-leaf path of each scoped conversation, all roles; off-path events, other conversations, older revisions and blob contents are not copied. Artifacts become hash-only placeholders under their original IDs. The snapshot is hashed before it is opened, opened read-only immutable (no lock, WAL or migration), and re-hashed afterwards; a leftover -wal/-journal file next to it is refused.\nRefusals (exit 1, code only, never conversation content): out_exists (--out or --manifest-out exists), snapshot_sha_mismatch, snapshot_has_wal, scope_unknown_id/scope_duplicate/scope_empty/scope_format, scope_mixed_origin, path_incomplete (no leaf, missing or foreign parent, cycle), source_deleted, artifact_missing, artifact_deleted, namespace_mismatch, zone_invalid, split_invalid. On failure only what this call created is removed.\nOutput: canonical manifest JSON g3-projection-manifest/1: counts, visible_bytes (definition g3-split-visible-bytes/1: non-blank text/audio_transcription parts of visible user/assistant text events on the path, LF-joined per conversation), per-conversation path hashes, namespace g3/<split>/<snap12>/<scope12>/<bind12>, store_manifest_sha256. No text, no timestamps, no ConfigID (that belongs to each profile's run manifest). Two runs give identical bytes. The store is a baseline: give each profile its own file-level copy and run source project verify on it before use. Writes plaintext conversation content into --out; use an encrypted volume."},
	"source project verify": {syntax: "g3 source project verify --store DIR --manifest JSON [--snapshot DB [--expect-snapshot-sha HEX64]] [--scope-file IDS]", summary: "Recompute the logical store hash and counts of a projected store (baseline or execution copy) and compare them with its manifest.", examples: "minerva-lab g3 source project verify --store ./g3-dev-store --manifest ./g3-dev.manifest.json\nminerva-lab g3 source project verify --store ./exec-terra --manifest ./g3-dev.manifest.json --snapshot ./minerva.db --scope-file ./dev.ids", notes: "Read-only: the store is opened read-only immutable (a leftover -wal is refused as store_has_wal); nothing is written. Checks store_manifest_mismatch, counts_mismatch, binding_mismatch, manifest_invalid, scope_mismatch, snapshot_sha_mismatch, snapshot_content_mismatch. Output: {status, store_manifest_sha256, conversations, events}; exit 1 on any mismatch."},
	"source scope":          {syntax: "g3 source scope --split-manifest JSON --out-dir DIR [--splits dev,cal,eval] [--expect dev=N,cal=M]", summary: "Write <split>.ids scope files from the private split manifest, checking duplicates and pairwise disjointness of all splits.", examples: "minerva-lab g3 source scope --split-manifest ./split-manifest.json --out-dir ./scope --splits dev,cal --expect dev=40,cal=34", notes: "Reads families[].split and families[].conversation_ids. Refuses scope_duplicate, scope_overlap (any two splits of the manifest share an ID, even a split not requested), scope_empty, scope_count_mismatch, out_exists (nothing partial is written). Files are sorted, LF, mode 0600, never overwritten. Output prints only counts and sha256 (scope_sha256 equals the namespace scope hash); no IDs."},
}

// sourceFlags registers the flags of one source command.
func sourceFlags(name string, f *flag.FlagSet, o *sourceOpts) {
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

// sourceSubcommand resolves "project", "project verify" or "scope" from the leading arguments.
func sourceSubcommand(args []string) (string, []string, bool) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "source", args, true
	}
	name, rest := "source "+args[0], args[1:]
	if name == "source project" && len(rest) > 0 && rest[0] == "verify" {
		name += " verify"
		rest = rest[1:]
	}
	_, ok := sourceHelp[name]
	return name, rest, ok
}

func writeSourceHelp(out io.Writer, name string) error {
	p := sourceHelp[name]
	var b bytes.Buffer
	fmt.Fprintf(&b, "Usage: minerva-lab %s\n\n%s\n", p.syntax, p.summary)
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	sourceFlags(name, f, &sourceOpts{})
	f.SetOutput(&b)
	b.WriteString("\nOptions (also --help, -h):\n")
	f.PrintDefaults()
	fmt.Fprintf(&b, "\nExamples:\n%s\n\n%s\n", p.examples, p.notes)
	_, err := out.Write(b.Bytes())
	return err
}

// cmdSource runs the stateless G3 projection commands. No data directory is opened or created.
func cmdSource(ctx context.Context, args []string, out, _ io.Writer) error {
	name, rest, ok := sourceSubcommand(args)
	if !ok {
		return errors.New("unknown command; run minerva-lab g3 source --help")
	}
	o := sourceOpts{}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sourceFlags(name, fs, &o)
	if parseErr := fs.Parse(rest); errors.Is(parseErr, flag.ErrHelp) {
		return writeSourceHelp(out, name)
	} else if parseErr != nil || fs.NArg() != 0 {
		return errors.New("invalid command arguments; run command --help")
	}
	if name == "source" {
		return writeSourceHelp(out, name)
	}
	if err := validateSource(name, o); err != nil {
		return err
	}
	// The product command cancelled on SIGTERM as well as Interrupt; keep that for this path only.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	return runSource(ctx, out, name, o)
}

func validateSource(name string, o sourceOpts) error {
	var pairs [][2]string
	switch name {
	case "source project":
		pairs = append(pairs, [2]string{o.snapshot, "snapshot"}, [2]string{o.expectSnapshotSHA, "expect-snapshot-sha"}, [2]string{o.scopeFile, "scope-file"},
			[2]string{o.splitName, "split"}, [2]string{o.zone, "time-zone"}, [2]string{o.outDir, "out"})
	case "source project verify":
		pairs = append(pairs, [2]string{o.storeDir, "store"}, [2]string{o.manifestPath, "manifest"})
	case "source scope":
		pairs = append(pairs, [2]string{o.splitManifest, "split-manifest"}, [2]string{o.outDir, "out-dir"})
		if _, err := parseExpect(o.expectCSV); err != nil {
			return err
		}
	}
	for _, p := range pairs {
		if strings.TrimSpace(p[0]) == "" {
			return fmt.Errorf("required option --%s is missing; run command --help", p[1])
		}
	}
	return nil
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
func runSource(ctx context.Context, out io.Writer, name string, o sourceOpts) error {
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
		return json.NewEncoder(out).Encode(rep)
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
		return json.NewEncoder(out).Encode(rep)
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
