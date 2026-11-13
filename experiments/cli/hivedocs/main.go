// Command minerva-lab owner hivedocs is a one-off importer of agent-authored documents
// from .hive-workspace directories into a Minerva store.
package hivedocs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"

	"aluna/minerva"
	"aluna/minerva/internal/storage/blobfs"
	"aluna/minerva/internal/storage/sqlite"
	"aluna/minerva/model"
	"aluna/minerva/source"
)

const help = `minerva-lab owner hivedocs: one-off import of agent-authored documents (.md/.yaml/.yml) from .hive-workspace roots.

Usage: minerva-lab owner hivedocs --roots FILE [--dry-run] [--write-index FILE] [--exclude FILE] --data STORE --space NAME
       minerva-lab owner hivedocs --repair-paths --data STORE --space NAME
       minerva-lab owner hivedocs --help | -h

Flags:
  --roots FILE        text file, one absolute .hive-workspace directory per line (# comments ok). Required.
  --data STORE        Minerva store directory (required unless --dry-run).
  --space NAME        target space (required unless --dry-run).
  --write-index FILE  JSON {abs_path: {"first_write", "last_write", "session", "write_shas": {sha256 of Write
                      content: RFC3339}}}, built by write_index.py.
  --exclude FILE      text file, one absolute directory per line (# comments ok); every document under
                      such a directory is skipped (directory boundary match), counted as skipped
                      "excluded". Relative paths are an error. Optional.
  --dry-run           print counts only (files/bytes by root and class, duplicates, skipped, date sources);
                      opens no store and writes nothing.
  --repair-paths      repair legacy hivedocs section links using preserved canonical sections only;
                      verifies contiguous byte ranges and original artifact SHA256. No roots/index,
                      dry-run or exclude flags. Reports repaired/unchanged counts and skipped IDs.
                      Preserves text, raw metadata and source time; repeat is a no-op.

Selection (per root, deterministic walk order):
  - only .md / .yaml / .yml, UTF-8 text, 1 byte .. 8 MiB; symlinks ignored
  - skip hidden dirs (.git, .review-worktree, .outer-review-artifacts, .capability-cache, nested
    .hive-workspace, .hive-worktrees, .claude/worktrees), dirs node_modules target dist build
    __pycache__ venv coverage cache out tmp logs ticket-stores private store store-b blobs
  - skip any directory holding .git, package.json, Cargo.toml, go.mod, pyproject.toml or
    requirements.txt, with its whole subtree (code repos)
  - skip secret-like names (secret, token, credential, auth, *.env, env.sh, owner-notes*)
  - skip project mechanical families: inline_contracts/, *receipts/ dirs, review-context-*.md,
    *.epoch-* archive copies
  - under features/<name>/ keep only agent docs: file name starting PRD BRIEF PLAN RESEARCH DECISION
    REVIEW CONVERGENCE SUMMARY BOARD TICKET DECOMPOSITION BRAINSTORM WAVE SWARM CONTRACT_PROPOSAL
    HANDOFF NOTES FINDINGS VERIFY, or inside waves swarm brainstorm(s) briefs reviews research
    decisions plans prd tickets board verification contract_proposals decomposition (first 3 levels)
  - dedup by sha256 across all roots: first path (roots in file order, then path order) wins
  Classes in counts: tickets, features, brainstorm, swarm, reviews, notes, research, root, other.

Import: one conversation per file (key = absolute path, title = frontmatter title or relative path,
workspace = nearest .git ancestor of the file's dir, else the dir holding .hive-workspace). One event
per markdown heading section (kind document, role other, exact text, locator = byte range + heading
path), linked in file order with the last section as active leaf; frontmatter and preamble form the first section. Ticket frontmatter fields (id title status
priority ticket_type created updated depends_on parent_ticket feature_id assigned_project) go into each
event's raw JSON only (conversations have no metadata field). Flat "key: value" frontmatter only.

Source time of a document (shared by all its sections; never invented, no midnight fill):
  write_event_exact  a Claude Write event in --write-index whose content sha256 equals the current
                     file bytes: instant, source write_event, the LATEST such event (sets OccurredAt)
  frontmatter_day    frontmatter "created" day: precision day, source frontmatter_created (OccurredAt unset)
  not_after_file_mtime / not_after_git_commit
                     a bound only (precision not_after, never an event time): the earliest of the
                     file mtime and, if the root is in a git repo, the committer date of the earliest
                     commit holding exactly these bytes at this path
  none               no candidate (reason no_time_source); the document is still imported
The index first/last write of any kind (Edit/patch carry no full content) and the file mtime only
prove the path existed or was touched; they are kept in raw as hint_first_write, hint_last_write,
hint_file_mtime, never as the event time. Dry-run counts date_sources and write_events_unmatched
(docs with write events, none of which wrote the current bytes).

Output: JSON counts on stdout (dry-run: summary only; import: receipt + summary). No document
content is ever printed. Re-running on unchanged files creates and revises nothing.
Destructive/privacy: reads the listed roots, writes only to --data; no network or model calls.

Example: minerva-lab owner hivedocs --roots roots.txt --dry-run`

// RunCLI preserves the standalone command contract for the laboratory entry point.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if err := run(args, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "minerva-lab owner hivedocs:", err)
		return 1
	}
	return 0
}

func run(args []string, out, errOut io.Writer) error {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			fmt.Fprintln(out, help)
			return nil
		}
	}
	fs := flag.NewFlagSet("minerva-lab owner hivedocs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	rootsFile := fs.String("roots", "", "")
	data := fs.String("data", "", "")
	space := fs.String("space", "", "")
	indexFile := fs.String("write-index", "", "")
	excludeFile := fs.String("exclude", "", "")
	dry := fs.Bool("dry-run", false, "")
	repair := fs.Bool("repair-paths", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errors.New("invalid arguments; see --help")
	}
	if *repair {
		if *data == "" || *space == "" || *dry || *rootsFile != "" || *indexFile != "" || *excludeFile != "" {
			return errors.New("--repair-paths requires only --data and --space; see --help")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		r, err := repairPaths(ctx, *data, *space)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(r)
	}
	if *rootsFile == "" || (!*dry && (*data == "" || *space == "")) {
		return errors.New("--roots is required, and --data and --space unless --dry-run; see --help")
	}
	roots, err := readRoots(*rootsFile)
	if err != nil {
		return err
	}
	excludes, err := readExcludes(*excludeFile)
	if err != nil {
		return err
	}
	idx, err := readIndex(*indexFile)
	if err != nil {
		return err
	}
	docs, sum, err := collect(roots, excludes, idx)
	if err != nil {
		return err
	}
	if *dry {
		return json.NewEncoder(out).Encode(sum)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	receipt, err := importDocs(ctx, *data, *space, docs)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{"receipt": receipt, "summary": sum})
}

// importDocs uses the same service path as `minerva import` (Service.ImportSnapshot ->
// app.Service.Import -> Repository.CommitBatch), with the hivedocs adapter registered.
func importDocs(ctx context.Context, dataDir, space string, docs []*docInfo) (model.ImportReceipt, error) {
	var zero model.ImportReceipt
	blobs, err := blobfs.New(filepath.Join(dataDir, "blobs"))
	if err != nil {
		return zero, err
	}
	repo, err := sqlite.Open(ctx, dataDir, blobs)
	if err != nil {
		return zero, err
	}
	svc, err := minerva.New(repo, repo, blobs, newAdapter(docs))
	if err != nil {
		repo.Close()
		return zero, err
	}
	defer svc.Close()
	snap := source.Snapshot{Root: "/"}
	h := sha256.New()
	sort.Slice(docs, func(i, j int) bool { return docs[i].Abs < docs[j].Abs })
	for _, d := range docs {
		snap.Files = append(snap.Files, source.File{Path: snapPath(d.Abs), SHA256: d.SHA, Size: d.Size})
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%v\x00%s\n", d.Abs, d.SHA, d.DateSource, d.Occurred, d.Day+boundAt(d))
	}
	if len(snap.Files) == 0 {
		return zero, errors.New("no documents selected")
	}
	snap.Fingerprint = hex.EncodeToString(h.Sum(nil))
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	return svc.ImportSnapshot(ctx, auth, "hivedocs", "hivedocs", space, snap)
}
