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
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/adapters/chatgpt"
	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/adapters/codex"
	"github.com/YegorMy/minerva/internal/adapters/opencode"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

const maxMemoryFile = 1 << 20

func main() {
	if err := execute(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "minerva:", err)
		os.Exit(exitCode(err))
	}
}

type commandOptions struct {
	claudeRoot, codexRoot, alunaRoot                            string
	incremental                                                 bool
	importRun, completedRun                                     string
	provider, path, origin, space, query, role, tier, agent     string
	event, memory, file, destination, backup, journal, artifact string
	limit                                                       int
	revision                                                    int64
	raw, confirm, mainSessions                                  bool
	progress, syncMode, timeZone                                string
	embeddingConfig, rerankConfig, strategy                     string
	maxItems                                                    int
	allowHosted, quotes                                         bool
	stdio                                                       bool
	configPath, requestPath, captureDir, projectMapPath         string
	pinBudget                                                   int
	turnFile                                                    string
	areas                                                       map[string]bool
	timeout, callTimeout                                        time.Duration
	// extract run|status|resume
	jobID, scopeFile, ledger, priceTable, maxCalls, maxUSD, reportPath string
	concurrency                                                        int
	batchDir                                                           string
	batchRequests, batchBytes                                          int
	batchTokens                                                        int64
	// init
	prefix, modelDir, label string
	port                    int
	dryRun, spaceSet        bool
	importHistory           bool
}

// commandFlags is shared by parsing and help generation. Flags are defined once.
func commandFlags(name string, o *commandOptions) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard) // flag errors can contain user-provided secret values.
	if name == "owner" || name == "serve" || name == "source search" || name == "source timeline" {
		f.StringVar(&o.timeZone, "time-zone", "", "default IANA time zone for calendar dates (default: system local)")
	}
	if name == "owner" || name == "serve" || name == "evidence search" || name == "memory recall" {
		f.StringVar(&o.rerankConfig, "rerank-config", "", "loopback reranker JSON, at most 64 KiB; scores the query and candidate texts")
	}
	switch name {
	case "init":
		f.BoolVar(&o.dryRun, "dry-run", false, "print the plan only: no checks, network, files, services or client commands")
		f.BoolVar(&o.importHistory, "import-history", false, "import all earlier and new Claude Code and Codex main sessions (default: no history is read)")
		f.StringVar(&o.prefix, "prefix", "", "absolute installation directory (default ~/.local/share/minerva)")
		f.IntVar(&o.port, "port", 8000, "loopback port of oMLX")
		f.StringVar(&o.label, "label", "org.minerva.standalone.owner", "owner LaunchAgent label, org.minerva.standalone.NAME")
		f.Func("space", "memory namespace for the clients, the checks and index preparation (default personal, or the space of an existing owner job)", func(v string) error {
			o.space, o.spaceSet = v, true
			return nil
		})
		f.StringVar(&o.modelDir, "model-dir", "", "absolute directory oMLX scans for models (default ~/.omlx/models)")
		f.StringVar(&o.progress, "progress", "auto", "steps on stderr: auto or never")
	case "heap build", "heap status":
		f.StringVar(&o.space, "space", "", "memory namespace (required)")
		if name == "heap build" {
			f.StringVar(&o.progress, "progress", "auto", "phase progress on stderr: auto, always, never")
		}
	case "compact-hook":
		f.StringVar(&o.space, "space", "", "namespace used by the Claude importer (required)")
		f.StringVar(&o.origin, "origin", "", "origin used by the Claude importer (required)")
	case "mcp":
		f.IntVar(&o.pinBudget, "pin-budget", model.DefaultPinBudget, "soft token budget for each memo (positive)")
		f.StringVar(&o.agent, "agent", "", "stable local agent name for self-assigned tasks (1–64 lowercase ASCII letters, digits, underscores or hyphens, starting with a letter)")
		f.StringVar(&o.space, "space", "", "optional default space_id for MCP tools")
		f.Func("turn-file", "optional harness file <conversation_id>.turn.json for the current turn", func(path string) error {
			if strings.TrimSpace(path) == "" {
				return model.ErrInvalid
			}
			o.turnFile = path
			return nil
		})
		f.Func("areas", "read-only access to these areas: comma-separated area IDs, ID/* includes sub-areas (default: all memory)", func(v string) (err error) {
			o.areas, err = model.ParseAreas(v)
			return err
		})
		f.BoolVar(&o.stdio, "stdio", false, "serve MCP over standard input and output (required)")
		f.DurationVar(&o.timeout, "timeout", 5*time.Minute, "timeout per owner tool call")
	case "owner", "serve":
		f.StringVar(&o.projectMapPath, "project-map", "", "optional explicit owner project-map JSON, at most1MiB; loaded once")
		if name == "serve" {
			f.BoolVar(&o.stdio, "stdio", false, "serve sequential read requests over JSON Lines on stdin/stdout (required)")
			f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a hosted embedding endpoint; sends query text to that service")
		} else {
			f.StringVar(&o.progress, "progress", "auto", "poll receipts on stderr: auto, always, never")
			f.StringVar(&o.alunaRoot, "aluna-root", "", "Aluna journal directory to poll every minute")
			f.StringVar(&o.claudeRoot, "claude-root", "", "Claude Code main-session source to poll every minute")
			f.StringVar(&o.codexRoot, "codex-root", "", "Codex main-session source to poll every minute")
			f.StringVar(&o.space, "space", "", "poll namespace, as used by the first import")
			f.StringVar(&o.origin, "origin", "", "poll source origin, as used by the first import")
		}
		f.StringVar(&o.embeddingConfig, "embedding-config", "", "embedding profile JSON matching the vector indexes, at most 64 KiB")
		f.DurationVar(&o.timeout, "timeout", 300*time.Second, "timeout per request")
	case "memory index build":
		f.StringVar(&o.space, "space", "", "namespace to index (required)")
		f.StringVar(&o.embeddingConfig, "embedding-config", "", "loopback embedding profile JSON, at most 64 KiB (required)")
	case "import recover":
		f.StringVar(&o.space, "space", "", "namespace of both import runs (required)")
		f.StringVar(&o.importRun, "run", "", "interrupted running/failed import run ID (required)")
		f.StringVar(&o.completedRun, "completed-run", "", "later completed replay with the exact same snapshot/adapter (required)")
	case "node list", "node open":
		f.StringVar(&o.requestPath, "request", "", "native request JSON file, at most1MiB (required)")
		f.StringVar(&o.projectMapPath, "project-map", "", "optional explicit owner project-map JSON, at most1MiB")
	case "heap node list", "heap node open", "heap path", "memory status", "memory recall", "memory evidence", "evidence open", "source search", "source around", "source timeline":
		f.StringVar(&o.requestPath, "request", "", "native request JSON file, at most 1 MiB (required)")
		if name == "memory recall" {
			f.StringVar(&o.embeddingConfig, "embedding-config", "", "embedding profile JSON matching the belief vector index, at most 64 KiB")
			f.BoolVar(&o.allowHosted, "allow-hosted", false, "permit a hosted embedding endpoint; sends query text to that service")
		}
	case "inspect", "import", "sync once":
		providers := "aluna, opencode, codex, claude, chatgpt"
		if name == "sync once" {
			providers = "aluna, opencode, codex, claude"
			f.BoolVar(&o.mainSessions, "main-sessions", false, "select only main Claude or Codex sessions")
			f.StringVar(&o.syncMode, "mode", string(model.SyncManual), "manual, poll, or verify")
		}
		f.StringVar(&o.provider, "provider", "", "source adapter: "+providers+" (required)")
		f.StringVar(&o.path, "path", "", "explicit source file or directory (required)")
		f.StringVar(&o.progress, "progress", "auto", "stderr progress: auto (spinner on terminals, periodic lines otherwise), always (force animation), never")
		if name != "inspect" {
			f.StringVar(&o.origin, "origin", "", "stable installation/account label; reuse on reimport (required)")
			f.StringVar(&o.space, "space", "", "private destination namespace (required)")
		}
	case "search":
		f.StringVar(&o.tier, "tier", "", "sleep receipt filter for the current revision: short, long, all (default all)")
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
			f.BoolVar(&o.incremental, "incremental", false, "rotate a third index copy and reproject changed events after warm-up")
			f.StringVar(&o.progress, "progress", "auto", "stderr progress: auto, always (same plain phase lines), never")
		} else {
			f.StringVar(&o.query, "query", "", "semantic query text, at most 4096 bytes (required)")
			f.StringVar(&o.strategy, "strategy", "", "rerank-v1 (default, including auto-v1), dense-only-v1, hybrid-rrf-v1, dense-identifier-priority-v1, dense-rerank-v1")
			f.IntVar(&o.maxItems, "max-items", 10, "maximum hits, from 1 to 100")
			f.BoolVar(&o.quotes, "quotes", false, "include the quoted span text for each hit (reveals private content)")
		}
	case "runner run", "runner smoke":
		runnerFlags(name, f, o)
	case "extract batch prepare", "extract batch submit", "extract batch poll", "extract batch collect":
		batchFlags(name, f, o)
	case "extract run", "extract resume", "extract status", "extract queue":
		extractFlags(name, f, o)
	case "open":
		f.StringVar(&o.event, "event", "", "canonical event ID returned by search (required)")
		f.Int64Var(&o.revision, "revision", 0, "exact revision; 0 selects current")
		f.BoolVar(&o.raw, "raw", false, "write exact original event JSON instead of the canonical JSON envelope")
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

// buildVersion is the version Go stamped into the binary, without its leading "v":
// the git tag, or a pseudo-version between tags. A build without a stamp reports "devel".
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "devel"
}

func execute(args []string, out, errOut io.Writer) error {
	return executeWith(args, out, errOut, prodExtractDeps())
}

// executeWith is execute with injectable extract dependencies (RFC-014 P2.4a §3.6).
func executeWith(args []string, out, errOut io.Writer, d extractDeps) (err error) {
	global := flag.NewFlagSet("minerva", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	data := global.String("data", "", "Minerva data directory; must precede command")
	version := global.Bool("version", false, "print the version and exit")
	if parseErr := global.Parse(args); errors.Is(parseErr, flag.ErrHelp) {
		return writeHelp(out, "root")
	} else if parseErr != nil {
		return errors.New("invalid global flags; run minerva --help")
	}
	args = global.Args()
	if *version {
		_, err = fmt.Fprintf(out, "minerva %s\n", buildVersion())
		return err
	}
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
	if (name == "heap" || name == "import" || name == "memory" || name == "index" || name == "evidence" || name == "runner" || name == "source" || name == "node" || name == "sync") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name += " " + rest[0]
		rest = rest[1:]
		if (name == "memory index" || name == "heap node") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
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
	if name == "heap" || name == "heap node" || name == "memory" || name == "memory index" || name == "index" || name == "evidence" || name == "runner" || name == "source" || name == "node" || name == "sync" {
		return writeHelp(out, name)
	}
	if err := validate(name, o); err != nil {
		return err
	}
	if name == "init" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runInit(ctx, out, errOut, *data, o)
	}
	if name == "compact-hook" {
		return runCompactHook(os.Stdin, out, o.space, o.origin, *data)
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
	if name == "memory index build" || (name == "owner" && o.embeddingConfig != "") {
		if emb, err = loadLoopbackEmbedder(o.embeddingConfig); err != nil {
			return err
		}
	}
	if (name == "evidence build" || name == "evidence search" || name == "memory recall" || name == "serve") && o.embeddingConfig != "" {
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
	if name == "heap status" {
		svc, err := minerva.OpenReadOnly(ctx, *data)
		if err != nil {
			return err
		}
		defer svc.Close()
		result, err := svc.HeapStatus(ctx, model.Auth{Principal: "local-owner", Owner: true}, o.space)
		if err != nil {
			return err
		}
		return encode(out, result)
	}
	if name == "owner" {
		return runOwner(ctx, *data, o, emb, errOut)
	}
	if name == "mcp" {
		return runMCP(ctx, *data, o)
	}
	if name == "serve" {
		return runServe(ctx, os.Stdin, out, *data, o, emb)
	}
	if name == "evidence search" || name == "memory recall" {
		return runSemanticCLI(ctx, out, *data, name, o, emb)
	}
	if name == "heap node list" || name == "heap node open" || name == "heap path" || name == "memory status" || name == "memory evidence" || name == "evidence open" || name == "source search" || name == "source around" || name == "source timeline" || name == "node list" || name == "node open" {
		return runReadTool(ctx, out, *data, name, o)
	}
	if name == "inspect" || name == "import" || name == "sync once" {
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
	var write model.BeliefWrite
	if name == "memory write" {
		write, err = readBeliefWrite(o.file)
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
	case "heap build":
		progress := startPhaseProgress(errOut, o.progress, "heap")
		result, err := svc.BuildHeap(ctx, auth, o.space, progress.set)
		progress.stop(err)
		if err != nil {
			return err
		}
		return encode(out, result)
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
	case "sync once":
		r, err := svc.SyncOnceWithOptions(ctx, auth, o.provider, o.origin, o.space, o.path, model.SyncOptions{Mode: model.SyncMode(o.syncMode), MainSessionsOnly: o.mainSessions})
		if r.Files != nil {
			if writeErr := encode(out, r); writeErr != nil {
				return writeErr
			}
		}
		return err
	case "import":
		r, err := svc.ImportPath(ctx, auth, o.provider, o.origin, o.space, o.path)
		if err != nil {
			return err
		}
		return encode(out, r)
	case "search":
		p, err := svc.SearchSources(ctx, auth, model.SearchQuery{Text: o.query, Tier: o.tier, SpaceID: o.space, Provider: o.provider, Role: o.role, Limit: o.limit})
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
		m, err := svc.Remember(ctx, auth, write)
		if err != nil {
			return err
		}
		return encode(out, m)
	case "memory history":
		h, err := svc.BeliefHistory(ctx, auth, o.memory)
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
	if o.timeZone != "" {
		if _, err := time.LoadLocation(o.timeZone); err != nil {
			return errors.New("invalid --time-zone: expected an IANA location")
		}
	}
	var pairs [][2]string
	switch name {
	case "heap node list", "heap node open", "heap path":
		return required(o.requestPath, "request")
	case "heap build", "heap status":
		if name == "heap build" && o.progress != "auto" && o.progress != "always" && o.progress != "never" {
			return errors.New("--progress must be auto, always, or never")
		}
		return required(o.space, "space")
	case "owner":
		if o.progress != "auto" && o.progress != "always" && o.progress != "never" {
			return errors.New("--progress must be auto, always, or never")
		}
		if o.timeout <= 0 {
			return errors.New("owner requires a positive --timeout")
		}
		if o.pollEnabled() {
			pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.origin, "origin"}, [2]string{o.embeddingConfig, "embedding-config"})
		} else if o.space != "" || o.origin != "" {
			return errors.New("owner polling requires --claude-root, --codex-root or --aluna-root")
		}
	case "compact-hook":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.origin, "origin"})
	case "serve", "mcp":
		if name == "mcp" && o.pinBudget <= 0 {
			return errors.New("--pin-budget must be positive")
		}
		if o.agent != "" && !model.ValidAgentName(o.agent) {
			return errors.New("invalid --agent name: use a lowercase letter followed by up to 63 lowercase letters, digits, underscores or hyphens")
		}
		if !o.stdio || o.timeout <= 0 {
			return errors.New(name + " requires --stdio and a positive --timeout")
		}
	case "memory index build":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.embeddingConfig, "embedding-config"})
	case "import recover":
		pairs = append(pairs, [2]string{o.space, "space"}, [2]string{o.importRun, "run"}, [2]string{o.completedRun, "completed-run"})
		if o.importRun != "" && o.importRun == o.completedRun {
			return errors.New("--run and --completed-run must identify different imports")
		}
	case "inspect", "import", "sync once":
		if o.progress != "auto" && o.progress != "always" && o.progress != "never" {
			return errors.New("--progress must be auto, always, or never")
		}
		if o.mainSessions && o.provider != "claude" && o.provider != "codex" {
			return errors.New("--main-sessions requires Claude or Codex")
		}
		if name == "sync once" && !model.SyncMode(o.syncMode).Valid() {
			return errors.New("--mode must be manual, poll, or verify")
		}
		if name == "sync once" && o.provider != "claude" && o.provider != "codex" && o.provider != "opencode" && o.provider != "aluna" {
			return errors.New("sync requires --provider aluna, claude, codex, or opencode")
		}
		if adapter(o.provider) == nil {
			return errors.New("--provider must be aluna, opencode, codex, claude, or chatgpt")
		}
		pairs = append(pairs, [2]string{o.path, "path"})
		if name != "inspect" {
			pairs = append(pairs, [2]string{o.origin, "origin"}, [2]string{o.space, "space"})
		}
	case "search":
		if !model.ValidSourceTier(o.tier) {
			return errors.New("--tier must be short, long, or all")
		}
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
			return errors.New("--strategy must be rerank-v1, auto-v1, dense-only-v1, hybrid-rrf-v1, dense-identifier-priority-v1, or dense-rerank-v1")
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
	case "memory status", "memory recall", "memory evidence", "evidence open", "source search", "source around", "source timeline", "node list", "node open":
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

func readBeliefWrite(path string) (model.BeliefWrite, error) {
	var w model.BeliefWrite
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
		return w, errors.New("invalid belief-write JSON; see memory write --help")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return w, errors.New("unexpected trailing knowledge JSON")
	}
	if err := w.ValidateForRemember(); err != nil {
		return model.BeliefWrite{}, errors.New("invalid belief-write JSON; see memory write --help")
	}
	return w, nil
}

func adapter(provider string) source.Adapter {
	switch provider {
	case "chatgpt":
		return chatgpt.New()
	case "claude":
		return claude.New()
	case "aluna":
		return aluna.New()
	case "codex":
		return codex.New()
	case "opencode":
		return opencode.New()
	}
	return nil
}

func encode(w io.Writer, v any) error { return json.NewEncoder(w).Encode(v) }
