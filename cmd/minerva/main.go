package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"aluna/minerva"
	"aluna/minerva/embed"
	"aluna/minerva/internal/adapters/chatgpt"
	"aluna/minerva/internal/adapters/claude"
	"aluna/minerva/internal/adapters/codex"
	"aluna/minerva/internal/adapters/opencode"
	"aluna/minerva/model"
	"aluna/minerva/source"
)

const maxMemoryFile = 1 << 20

func main() {
	if err := execute(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "minerva:", err)
		os.Exit(exitCode(err))
	}
}

type commandOptions struct {
	importRun, completedRun                                     string
	provider, path, origin, space, query, role                  string
	event, memory, file, destination, backup, journal, artifact string
	limit                                                       int
	revision                                                    int64
	raw, confirm                                                bool
	progress                                                    string
	embeddingConfig, strategy                                   string
	maxItems                                                    int
	allowHosted, quotes                                         bool
	configPath, requestPath, captureDir                         string
	timeout, callTimeout                                        time.Duration
	// extract run|status|resume
	jobID, scopeFile, ledger, priceTable, maxCalls, maxUSD, reportPath string
	concurrency                                                        int
	retry, retryStale, enableReplacement                               bool
	batchDir                                                           string
	batchRequests, batchBytes                                          int
	batchTokens                                                        int64
	// G3 source projection (scopeFile is shared with extract run)
	snapshot, expectSnapshotSHA, splitName, zone, namespace string
	outDir, manifestOut, storeDir, manifestPath             string
	splitManifest, splitsCSV, expectCSV                     string
}

// commandFlags is shared by parsing and help generation. Flags are defined once.
func commandFlags(name string, o *commandOptions) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard) // flag errors can contain user-provided secret values.
	switch name {
	case "memory index build":
		f.StringVar(&o.space, "space", "", "namespace to index (required)")
		f.StringVar(&o.embeddingConfig, "embedding-config", "", "loopback embedding profile JSON, at most 64 KiB (required)")
	case "import recover":
		f.StringVar(&o.space, "space", "", "namespace of both import runs (required)")
		f.StringVar(&o.importRun, "run", "", "interrupted running/failed import run ID (required)")
		f.StringVar(&o.completedRun, "completed-run", "", "later completed replay with the exact same snapshot/adapter (required)")
	case "memory recall", "memory evidence", "evidence open":
		f.StringVar(&o.requestPath, "request", "", "native request JSON file, at most 1 MiB (required)")
		if name == "memory recall" {
			f.StringVar(&o.embeddingConfig, "embedding-config", "", "embedding profile JSON matching the belief vector index, at most 64 KiB")
			f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a hosted embedding endpoint; sends query text to that service")
		}
	case "inspect", "import":
		f.StringVar(&o.provider, "provider", "", "source adapter: opencode, codex, claude, chatgpt (required)")
		f.StringVar(&o.path, "path", "", "explicit source file or directory (required)")
		f.StringVar(&o.progress, "progress", "auto", "stderr progress: auto (spinner on terminals, periodic lines otherwise), always (force animation), never")
		if name == "import" {
			f.StringVar(&o.origin, "origin", "", "stable installation/account label; reuse on reimport (required)")
			f.StringVar(&o.space, "space", "", "private destination namespace (required)")
		}
	case "search":
		f.StringVar(&o.space, "space", "", "namespace to search (required)")
		f.StringVar(&o.query, "query", "", "literal AND-matched words, at most 4096 bytes/32 words (required)")
		f.StringVar(&o.provider, "provider", "", "optional source adapter filter")
		f.StringVar(&o.role, "role", "", "optional reported speaker role filter")
		f.IntVar(&o.limit, "limit", 20, "maximum returned results, from 1 to 100")
	case "evidence build", "evidence search":
		f.StringVar(&o.space, "space", "", "namespace to index or search (required)")
		f.StringVar(&o.embeddingConfig, "embedding-config", "", "embedding profile JSON, at most 64 KiB; build: also builds the vector index; search: embeds the query (must equal the build config)")
		f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a non-loopback endpoint or the voyage provider; sends archive text (build) or the query (search) to a remote service")
		if name == "evidence build" {
			f.StringVar(&o.progress, "progress", "auto", "stderr progress: auto, always (same plain phase lines), never")
		} else {
			f.StringVar(&o.query, "query", "", "semantic query text, at most 4096 bytes (required)")
			f.StringVar(&o.strategy, "strategy", "", "auto-v1 (default when empty), dense-only-v1, hybrid-rrf-v1, dense-identifier-priority-v1")
			f.IntVar(&o.maxItems, "max-items", 10, "maximum hits, from 1 to 100")
			f.BoolVar(&o.quotes, "quotes", false, "include the quoted span text for each hit (reveals private content)")
		}
	case "runner run", "runner smoke":
		f.StringVar(&o.configPath, "config", "", "runner settings JSON, at most 64 KiB (required)")
		f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a non-loopback endpoint; sends the request/canary text to a remote service")
		f.StringVar(&o.captureDir, "capture-dir", "", "SYNTHETIC SMOKE ONLY: write raw CLI stdout and redacted meta of each CLI process run into this directory (off by default)")
		if name == "runner run" {
			f.StringVar(&o.requestPath, "request", "", "request JSON file, at most 1 MiB (required)")
			f.DurationVar(&o.timeout, "timeout", 0, "overall deadline, e.g. 90s (0: limits.timeout_ms, else 120s; the smaller one wins)")
		} else {
			f.DurationVar(&o.timeout, "timeout", 0, "deadline per check, e.g. 90s (0: 120s)")
		}
	case "extract batch prepare":
		extractFlags("extract run", f, o)
		f.StringVar(&o.batchDir, "batch-dir", "", "private shard directory (required; JSONL contains source text)")
		f.IntVar(&o.batchRequests, "batch-max-requests", 256, "maximum requests per shard (1..50000)")
		f.IntVar(&o.batchBytes, "batch-max-bytes", 16<<20, "maximum JSONL bytes per shard (1..200000000)")
		f.Int64Var(&o.batchTokens, "queued-input-tokens", 0, "available queued input-token quota for this model, after other batches (required)")
	case "extract batch submit", "extract batch poll", "extract batch collect":
		f.StringVar(&o.batchDir, "batch-dir", "", "private prepared shard directory (required)")
		f.StringVar(&o.configPath, "config", "", "pinned extract-config/1 JSON (required)")
		f.StringVar(&o.priceTable, "price-table", "", "pinned Batch price-table JSON (required)")
		f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit remote API access and source upload on submit")
		f.DurationVar(&o.timeout, "timeout", 0, "overall command deadline (0: no overall limit; individual HTTP requests are bounded)")
	case "extract run", "extract resume", "extract status", "extract queue":
		extractFlags(name, f, o)
	case "open":
		f.StringVar(&o.event, "event", "", "canonical event ID returned by search (required)")
		f.Int64Var(&o.revision, "revision", 0, "exact revision; 0 selects current")
		f.BoolVar(&o.raw, "raw", false, "write exact original event JSON instead of the canonical JSON envelope")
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
	case "memory write":
		f.StringVar(&o.file, "file", "", "knowledge-write JSON file, at most 1 MiB (required)")
	case "memory history":
		f.StringVar(&o.memory, "id", "", "canonical knowledge-item ID (required)")
	case "delete":
		f.StringVar(&o.artifact, "artifact", "", "whole captured artifact ID from source opening (required)")
		f.BoolVar(&o.confirm, "confirm", false, "explicitly authorize irreversible managed-content deletion (required)")
	case "backup":
		f.StringVar(&o.destination, "to", "", "new backup directory; existing destinations refused (required)")
	case "restore":
		f.StringVar(&o.backup, "from", "", "verified backup directory (required)")
		f.StringVar(&o.journal, "journal", "", "trusted CURRENT deletion journal, not a stale backup copy (required)")
	case "export":
		f.StringVar(&o.space, "space", "", "one namespace to export (required)")
		f.StringVar(&o.destination, "to", "", "new portable JSONL file; existing files refused (required)")
	}
	return f
}

func execute(args []string, out, errOut io.Writer) error {
	return executeWith(args, out, errOut, prodExtractDeps())
}

// executeWith is execute with injectable extract dependencies (RFC-014 P2.4a §3.6).
func executeWith(args []string, out, errOut io.Writer, d extractDeps) (err error) {
	global := flag.NewFlagSet("minerva", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	data := global.String("data", "", "Minerva data directory; must precede command")
	if parseErr := global.Parse(args); errors.Is(parseErr, flag.ErrHelp) {
		return writeHelp(out, "root")
	} else if parseErr != nil {
		return errors.New("invalid global flags; run minerva --help")
	}
	args = global.Args()
	if len(args) == 0 {
		return writeHelp(out, "root")
	}
	if args[0] == "extract" {
		if *data == "" {
			if *data, err = defaultData(); err != nil {
				return err
			}
		}
		return runExtract(args[1:], *data, out, errOut, d)
	}
	name, rest := args[0], args[1:]
	if (name == "import" || name == "memory" || name == "index" || name == "evidence" || name == "runner" || name == "source") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name += " " + rest[0]
		rest = rest[1:]
		if name == "source project" && len(rest) > 0 && rest[0] == "verify" {
			name += " verify"
			rest = rest[1:]
		}
		if name == "memory index" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			name += " " + rest[0]
			rest = rest[1:]
		}
	}
	if _, ok := commandHelp[name]; !ok {
		return errors.New("unknown command; run minerva --help")
	}
	o := commandOptions{}
	fs := commandFlags(name, &o)
	if parseErr := fs.Parse(rest); errors.Is(parseErr, flag.ErrHelp) {
		return writeHelp(out, name)
	} else if parseErr != nil || fs.NArg() != 0 {
		return errors.New("invalid command arguments; run command --help")
	}
	if name == "memory" || name == "memory index" || name == "index" || name == "evidence" || name == "runner" || name == "source" {
		return writeHelp(out, name)
	}
	if err := validate(name, o); err != nil {
		return err
	}
	if strings.HasPrefix(name, "source ") {
		// No data directory is opened or created: projection reads explicit paths only.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runSource(ctx, out, name, o)
	}
	if name == "runner run" || name == "runner smoke" {
		// No data directory is opened or created: the runner is stateless.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if name == "runner run" {
			return runRunnerRun(ctx, out, o)
		}
		return runRunnerSmoke(ctx, out, o)
	}
	if name == "restore" && *data == "" {
		return errors.New("restore requires an explicit --data NEW_DIRECTORY before the command")
	}
	var emb embed.Embedder
	if name == "memory index build" {
		if emb, err = loadBeliefEmbedder(o.embeddingConfig); err != nil {
			return err
		}
	}
	if (name == "evidence build" || name == "evidence search" || name == "memory recall") && o.embeddingConfig != "" {
		purpose := "search"
		if name == "evidence build" {
			purpose = "build"
		}
		if emb, err = loadEmbedder(o.embeddingConfig, o.allowHosted, purpose); err != nil {
			return err
		}
	}
	if *data == "" {
		*data, err = defaultData()
		if err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if name == "memory recall" || name == "memory evidence" || name == "evidence open" {
		return runReadTool(ctx, out, *data, name, o, emb)
	}
	if name == "inspect" || name == "import" {
		var finish func(error)
		ctx, finish = startProgress(ctx, errOut, name, o.progress)
		defer func() { finish(err) }()
	}
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if name == "inspect" {
		snapshot, cleanup, err := source.Capture(ctx, o.path, o.provider)
		if err != nil {
			return err
		}
		defer cleanup()
		manifest, err := source.Inspect(ctx, adapter(o.provider), snapshot)
		if err != nil {
			return err
		}
		return encode(out, manifest)
	}
	if name == "restore" {
		if err := minerva.Restore(ctx, o.backup, *data, o.journal); err != nil {
			return err
		}
		return encode(out, map[string]string{"status": "restored"})
	}
	var write model.MemoryWrite
	if name == "memory write" {
		write, err = readMemory(o.file)
		if err != nil {
			return err
		}
	}
	var openOpts []minerva.Option
	var usage *usageEmbedder
	if emb != nil {
		usage = newUsageEmbedder(emb)
		openOpts = append(openOpts, minerva.WithEmbedder(usage))
	}
	svc, err := minerva.Open(ctx, *data, openOpts...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := svc.Close(); err == nil {
			err = closeErr
		}
	}()
	switch name {
	case "memory index build":
		return runBeliefIndexBuild(ctx, svc, auth, o.space, out)
	case "import recover":
		r, err := svc.RecoverImport(ctx, auth, o.space, o.importRun, o.completedRun)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "evidence build":
		r, err := runEvidenceBuild(ctx, svc, auth, o, usage, errOut)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "evidence search":
		r, err := runEvidenceSearch(ctx, svc, auth, o)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "import":
		r, err := svc.ImportPath(ctx, auth, o.provider, o.origin, o.space, o.path)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "search":
		p, err := svc.SearchSources(ctx, auth, model.SearchQuery{Text: o.query, SpaceID: o.space, Provider: o.provider, Role: o.role, Limit: o.limit})
		if err != nil {
			return err
		}
		return encode(out, p)
	case "open":
		e, err := svc.OpenSource(ctx, auth, model.SourceRef{EventID: o.event, Revision: o.revision})
		if err != nil {
			return err
		}
		if o.raw {
			if len(e.Raw) == 0 {
				return errors.New("original event JSON unavailable")
			}
			_, err = out.Write(e.Raw)
			return err
		}
		return encode(out, e)
	case "memory write":
		m, err := svc.WriteMemory(ctx, auth, write)
		if err != nil {
			return err
		}
		return encode(out, m)
	case "memory history":
		h, err := svc.MemoryHistory(ctx, auth, o.memory)
		if err != nil {
			return err
		}
		return encode(out, h)
	case "delete":
		r, err := svc.DeleteArtifact(ctx, auth, o.artifact)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "index rebuild":
		err = svc.RebuildIndex(ctx, auth)
	case "backup":
		err = svc.Backup(ctx, auth, o.destination)
	case "export":
		err = svc.Export(ctx, auth, o.space, o.destination)
	}
	if err != nil {
		return err
	}
	return encode(out, map[string]string{"status": "completed", "operation": name})
}

func validate(name string, o commandOptions) error {
	required := func(value, flagName string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("required option --%s is missing; run command --help", flagName)
		}
		return nil
	}
	var pairs [][2]string
	switch name {
	case "memory index build":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.embeddingConfig, "embedding-config"})
	case "import recover":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.importRun, "run"}, [2]string{o.completedRun, "completed-run"})
		if o.importRun != "" && o.importRun == o.completedRun {
			return errors.New("--run and --completed-run must identify different imports")
		}
	case "inspect", "import":
		if o.progress != "auto" && o.progress != "always" && o.progress != "never" {
			return errors.New("--progress must be auto, always, or never")
		}
		if adapter(o.provider) == nil {
			return errors.New("--provider must be opencode, codex, claude, or chatgpt")
		}
		pairs = append(pairs, [2]string{o.path, "path"})
		if name == "import" {
			pairs = append(pairs, [2]string{o.origin, "origin"}, [2]string{o.space, "space"})
		}
	case "search":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.query, "query"})
		if o.limit < 1 || o.limit > 100 {
			return errors.New("--limit must be between 1 and 100")
		}
		if len(o.query) > 4096 || len(strings.Fields(o.query)) > 32 {
			return errors.New("query exceeds 4096 bytes or 32 words")
		}
		if o.provider != "" && adapter(o.provider) == nil {
			return errors.New("unsupported --provider filter")
		}
	case "evidence build":
		pairs = append(pairs, [2]string{o.space, "space"})
		if o.progress != "auto" && o.progress != "always" && o.progress != "never" {
			return errors.New("--progress must be auto, always, or never")
		}
	case "evidence search":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.query, "query"})
		if o.maxItems < 1 || o.maxItems > 100 {
			return errors.New("--max-items must be between 1 and 100")
		}
		if len(o.query) > 4096 {
			return errors.New("query exceeds 4096 bytes")
		}
		if _, err := model.EffectiveStrategy(model.SearchStrategy(o.strategy)); err != nil {
			return errors.New("--strategy must be auto-v1, dense-only-v1, hybrid-rrf-v1, or dense-identifier-priority-v1")
		}
	case "open":
		pairs = append(pairs, [2]string{o.event, "event"})
		if o.revision < 0 {
			return errors.New("--revision must not be negative")
		}
	case "runner run":
		pairs = append(pairs, [2]string{o.configPath, "config"}, [2]string{o.requestPath, "request"})
		if o.timeout < 0 {
			return errors.New("--timeout must not be negative")
		}
	case "runner smoke":
		pairs = append(pairs, [2]string{o.configPath, "config"})
		if o.timeout < 0 {
			return errors.New("--timeout must not be negative")
		}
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
	case "memory recall", "memory evidence", "evidence open":
		pairs = append(pairs, [2]string{o.requestPath, "request"})
	case "memory write":
		pairs = append(pairs, [2]string{o.file, "file"})
	case "memory history":
		pairs = append(pairs, [2]string{o.memory, "id"})
	case "delete":
		pairs = append(pairs, [2]string{o.artifact, "artifact"})
		if !o.confirm {
			return errors.New("deletion requires explicit --confirm; run minerva delete --help")
		}
	case "backup":
		pairs = append(pairs, [2]string{o.destination, "to"})
	case "restore":
		pairs = append(pairs, [2]string{o.backup, "from"}, [2]string{o.journal, "journal"})
	case "export":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.destination, "to"})
	}
	for _, p := range pairs {
		if err := required(p[0], p[1]); err != nil {
			return err
		}
	}
	if len(o.origin) > 256 || len(o.space) > 256 {
		return errors.New("origin/space exceeds 256 bytes")
	}
	return nil
}

func defaultData() (string, error) {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "minerva"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot determine home directory")
	}
	return filepath.Join(home, ".local", "share", "minerva"), nil
}

func readMemory(path string) (model.MemoryWrite, error) {
	var w model.MemoryWrite
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return w, errors.New("knowledge input must be a readable regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return w, errors.New("cannot open knowledge input")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxMemoryFile+1))
	if err != nil {
		return w, errors.New("cannot read knowledge input")
	}
	if len(b) > maxMemoryFile {
		return w, errors.New("knowledge input exceeds 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&w); err != nil {
		return w, errors.New("invalid knowledge-write JSON; see memory write --help")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return w, errors.New("unexpected trailing knowledge JSON")
	}
	return w, nil
}

func adapter(provider string) source.Adapter {
	switch provider {
	case "chatgpt":
		return chatgpt.New()
	case "claude":
		return claude.New()
	case "codex":
		return codex.New()
	case "opencode":
		return opencode.New()
	}
	return nil
}

func encode(w io.Writer, v any) error { return json.NewEncoder(w).Encode(v) }
