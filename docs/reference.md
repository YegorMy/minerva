# Minerva reference

Every command and API in detail. New here? Start with the [README](../README.md). Run the commands from the repository root.

Minerva is a standalone, local store for conversation evidence and curated knowledge. It provides a Go API and a local CLI and depends on no other Aluna component. Morpheus handles memory extraction, including asynchronous OpenAI Batch jobs, through explicit runner adapters. Storage works without model calls; there is no network listener. Hosted generation or embedding endpoints require explicit opt-in. Agents can read memory through an MCP server on standard input and output.

The module builds two binaries: `minerva` for memory operations and `minerva-lab` for experiments, benchmarks, judges and owner-specific tools. Both use the same product packages. The product does not import the laboratory; unit and integration tests stay beside the code they verify. See [the laboratory guide](../experiments/README.md) for experiment commands and the old-to-new command map.

## Quick start

Requires Go 1.26 or newer. `make build` writes `out/minerva` and `out/minerva-lab`; `make build-product` builds only the product. Override the output directory with `OUT=/path/to/new-build`. The demo transcript is synthetic and contains no private data.

```sh
go run ./cmd/minerva --help
go run ./cmd/minerva inspect --provider claude --path testdata/demo
go run ./cmd/minerva --data ./data import --provider claude --path testdata/demo --origin demo-project --space demo
# Repeat after more complete lines arrive. Changed files commit independently.
go run ./cmd/minerva --data ./data sync once --provider claude --path testdata/demo --origin demo-project --space demo
go run ./cmd/minerva --data ./data search --space demo --query "local project note"
```

### Connect an agent to a running owner

For a new Apple Silicon Mac, one command sets up both local models, the owner at
login, a real search check and the Claude Code and Codex connections. It is safe
to repeat and keeps an existing store (details and prerequisites in the
[standalone installation guide](../install/INSTALL.md)):

```sh
go run ./cmd/minerva init --dry-run
go run ./cmd/minerva init
# an existing store: keep its directory, so the memory stays yours
go run ./cmd/minerva --data /absolute/path/to/store init
```

On a store without a published search index, `init` reports "no search index yet"
(checked on the synthetic demo only). A polling owner builds the first index
itself; for a store you already run an owner on, stop your own owner as printed and
repeat with the same `--data`. `reranker_unconfigured` in a search result is a
different cause: the owner was started without the reranker. Run the service parts
separately with `install/install.sh` if you prefer (see the guide).

The manual steps follow for other setups.

To use the same store across your Claude Code projects, register the binary
once with absolute paths.

```sh
claude mcp add --scope user --transport stdio minerva -- /absolute/path/to/minerva --data /absolute/path/to/store mcp --stdio --space personal --agent claude --pin-budget 2000
```

For access in a single project, run the command from that project with `--scope project`.

For Codex, register the same store with a separate agent identity:

```sh
codex mcp add minerva -- /absolute/path/to/minerva --data /absolute/path/to/store mcp --stdio --space personal --agent codex
```

Open a **new Codex thread** to see the tools. For tools that ask for your
native session ID, read `CODEX_THREAD_ID` in that thread's shell. When looking
up imported history, use provider `codex` and the origin used for the import
(`local` with the installer). In a standalone client the agent calls `search`
to bring quotes into the conversation itself.

The client starts the MCP process. Each tool call connects to the running
`minerva owner` for that store using its private Unix socket. The server exposes
the local owner's memory tools to the client, including context catalog edits. The owner's embedding and reranker
configuration applies to semantic searches.

To give a client read-only access to part of the memory, start it with
`--areas`: `minerva --data ~/minerva mcp --stdio --areas '<area-id>/*,<other-id>'`.
An ID opens that area alone and `ID/*` opens it with its sub-areas, so anything
later moved or created under it is shown too. The client then gets only
`context_find`, `area_tree`, `memory_memo`, `context_overview`, `task_list` and
`project_note_read`; conversations, search and every write are closed, and the
global memo is empty. Without `--areas` the client reads all memory. This is a
boundary inside Minerva, not a sandbox: an agent with shell access can read the
database directly.

Keep each client's `--agent` name stable so it can find its own tasks across sessions.
With `--turn-file`, omit `session_id` on write tools to use the conversation named by the host. An explicit ID must match. Supply the original arguments when retrying a previously accepted note or card. Standalone clients follow each tool’s session ID requirements.

A pinned `memory_note` can cite the current owner message with `source: {"kind":"owner_turn","quote":"exact words"}` when the harness supplies `--turn-file`. The owner can catch up that conversation from its configured Aluna journal directory.

With `memory_note`, create a commitment or plan using `assignee=self` to take
a task on your own initiative. Supply the current session and a unique request ID.
A self-task can start without a quotation. Attach a verified quote in a later
revision. Use `task_list` with `assignee=self` after reconnecting to find your
open self-tasks. The exact filter `agent:aluna` also includes cited assignments
to that agent. The legacy value `agent` lists tasks whose assignee was unnamed.

Use `project_note_write` to save a private draft under a topic in a context.
An explicit `publish` with exact imported quotations makes the card visible in
the context's catalog. Its author is the named agent. Each quotation opens its
original revision and shows the speaker's role. Use `project_note_read` with
the context ID to browse topics and titles, or add a card ID to read its text.
Choose `drafts=true` to see your own drafts, or `retired=true` for your archive. Lists run newest first. A `draft` or `publish` revision
replaces the full card and checks `expected_revision`. With `action=edit`, pass
`context_id`, `id`, `expected_revision` and `edits`: each `old` must match the current
text exactly once, and `new` replaces it (an empty `new` deletes it). Edits apply in
order, and a failed edit saves nothing. The state and quotations are kept;
`title` and `topic` change only when passed, and `edits` may be omitted then.
Retiring a card moves it to your archive and keeps its text; `project_note_read`
with `retired=true` lists the archive. `action=restore` with `context_id`, `id` and
`expected_revision` returns the card as it was before retirement, with the same
text, state and quotations.

Use `card_write` with a stable agent name to draft or publish a person or event.
Cite the identity in `sources` and give each state line and link its own sources.
With a configured turn file, `owner_turn` takes an exact quote from the current
owner message. Use `ref` for an imported message revision. A first publication
with a matching name returns `conflict` and candidate IDs, titles and revisions.
Use `card_read` to inspect a candidate. For a different person or event with the
same name, pass the candidate IDs in `distinct_from`.

Change an existing card with `action=edit`: send `id`, `expected_revision` and
only what changes, naming lines, links and their sources by the `n` numbers from
`card_read`. The `card_read` MCP tool leaves out quote texts by default. Pass
`quotes=true` for the same card with every quote, keeping `revision` if you read
a historical one, or open one source with `source_around` and its `span` or
`ref`. A `publish` with `id` and `expected_revision` replaces the whole card and
needs every source again, each span with its exact quote. After upgrading
Minerva, restart the process that owns the database before the MCP clients,
because `n` and `edit` come from it.

An alias added during an update can match another card. Both matches are marked
ambiguous on a turn. Retrying the same write with the same `request_id` returns
the original revision with outcome `replayed`. Surface path IDs are opaque to
clients. An alias path contains a digest of the normalized name. Paths also
identify endpoints and can be correlated across turns, so keep them in the
private journal.

Use `search` for ranked evidence with quotes. Pass a hit's source coordinates to
`source_around` to open the exact saved revision. Use `source_search` for literal
words and tier filters. `memory_status` locates the last observed compact marker
for a conversation. `source_timeline` with `order=session_back` and
`scope.conversation_id` reads the general arrival feed. Use `order=branch_back`
to follow the selected branch or continue from a saved message reference.
With `--turn-file`, `source_timeline` also accepts `current_conversation=true` instead
of `scope` to read the bound conversation; then the server instructions point to it
rather than `memory_status`, which does not apply to an Aluna window change.

Use `heap_node_list` at level 4 to browse broad topics, then `heap_node_open`
to see child topics and message examples. Pass an example's `ref` to
`source_around` and read its `conversation_id` there. Pass that exact message
ref as `source` to `heap_path` to find its topic in the current generation.
Before the first publication, heap tools report `not_found` and explain that the
space has no published generation. Once a snapshot exists, newly imported
messages can open before they join it. Their path reports `outside_snapshot`.
An old revision returns `conflict` from `heap_path` and remains readable at its
exact reference through `source_around` while retained.

Use `context_find` with a space and a name or ID to find a work or life context.
A partial or ambiguous name returns candidates. Select an area by ID or pass a
`path` array of literal name segments to `context_find`. A slash inside a name
stays in its segment. Use `after_id` with the returned `next_after` to continue.
An area can belong to several parents. Names and aliases must be unique among
siblings and among roots. A rename keeps the old name as an alias.

Use `context_edit` to create an area with `parent_ids`, link or unlink it with
`id` and `parent_id`, rename it, add an alias or merge it into `target_id`.
For example, creating `api` under both groups takes
`{"action":"create","name":"api","parent_ids":["<backend-id>","<microservices-id>"],"request_id":"group-api","source":{"kind":"self"}}`
in the selected space. Save the receipt; retrying the same request returns the
original result. For an owner's message, use `source.kind=ref` with its event
ID and revision. An excerpt additionally takes the exact span and quotation.
Legacy creates without a request ID reuse a matching root.

Use `context_mark` to attach a context to an exact `event_id` and `revision`.
Supply your session ID for attribution. A source in your own conversation
(`own_conversation_id`) marks the conversation by default. A source found in
another chat marks just its message. `context_marks` returns conversation-wide
marks as `conversation_contexts` and marks on an exact source revision as
`message_marks`. The `marks` array still contains every returned mark. Use a
mark ID to read its revision history or remove it with its expected revision.

Use `conversation_tag_edit` with `action=assign` or `remove` and a tag ID from
the project's `task_tag_list`. Assignment requires a conversation-wide mark for
that project. Removing the mark clears those conversation tags. If you restore
the mark, assign the tags again. `conversation_tag_list` finds conversations by
one tag ID or name within the selected project.

### Restore the memory pointer after Claude Code compacts

For the user-scoped `minerva` registration, add this entry to the
`hooks.SessionStart` array in `~/.claude/settings.json` (or
`$CLAUDE_CONFIG_DIR/settings.json` if configured). Keep any
existing hooks and add this entry once. Set the binary path and use the exact
space and origin of the Claude Code import.

```json
{
  "hooks": {
    "SessionStart": [{
      "matcher": "startup|compact",
      "hooks": [{
        "type": "command",
        "command": "'/absolute/path/to/minerva' --data '/absolute/path/to/store' compact-hook --space personal --origin local"
      }]
    }]
  }
}
```

At startup and after compaction the hook asks the running owner for this session's
named contexts, open and overdue tasks, and recent decisions. An unknown working
directory never selects a context. Directory hints contain names only. After
compaction the recovery pointer also works while the owner is offline.
To remove the hook, remove its SessionStart entry.

`memory_note` writes an exact quote and span from a user or assistant message.
Choose a named context and a unique request ID. New tasks use record kind
`plan` or `commitment` with assignee `owner`, `agent` (explicit self-assignment)
or `other:NAME`. An optional `due` is a local calendar date. Updates and closure
require the note ID and expected revision. Completing or cancelling a task also
requires a reason. `context_overview` returns current tasks and decisions with
their source spans. Set `owner --time-zone Europe/Moscow` to use Moscow calendar dates for all clients, including the startup hook and MCP. The default is the host zone. A JSONL client can set `serve --stdio --time-zone`, and an explicit `time_zone` in a request takes precedence. Codex can supply provider `codex`, the configured import
origin and the value of `CODEX_THREAD_ID` from its shell. Claude and ChatGPT
accept their native session IDs with the appropriate provider and origin.

Import an Aluna harness journal with `minerva --data ./data sync once --provider aluna --path ./sessions --origin laptop --space personal`. Files are named `<conversation_id>.jsonl`. Each pass imports complete lines; a later pass reads new lines after the saved position. Only owner and Aluna message text enters dialogue search and extraction. Tool output, recalled quotes and replay metadata remain in the raw journal. A host can call `LookupJournalEvent(ctx, space, origin, sessionID, eventID)` after import and pass the returned source revision to `WriteOwnerMark`.

For histories previously imported one file at a time, run the first `sync once`
on each original file with its original provider, origin and space. Subsequent
directory scans then reuse the same source labels. Keep the source files at
their original absolute paths. Moving the root changes their sync identities.
If that also changes the relative label, Codex records without native IDs can
appear twice.

Use `--main-sessions` to import primary Claude and Codex sessions. With Claude,
the filter skips files below `subagents/` and files named `agent-*.jsonl`. With
Codex, it reads the first complete `session_meta` record and checks its subagent
source and parent thread. The receipt counts excluded files under
`files.excluded_subagents`. A missing or incomplete Codex header is reported
under `files.unclassified` and checked again on a later pass. The filter applies
to direct files and directories. Previously imported evidence stays accessible.

For a minute-by-minute importer, use `sync once --mode poll` for short passes
and schedule `sync once --mode verify` once nightly on the same selection.
Polling skips unchanged files by metadata. For enrolled JSONL logs it verifies
the last 64 KiB of the committed prefix and imports only new complete lines.
When only the modification time changes on a fully imported JSONL file of up
to 512 MiB, polling checks its SHA-256 before opening the import transaction.
A stable match keeps the cursor and updates the saved file timestamp.
Each raw segment, its occurrences, new events, search updates and parser cursor
commit together. On restart, fallback IDs keep the original file label and
physical source line. Segment references add their source byte offset and the
line inside the raw artifact. A changed file identity, truncation or a failed
prefix check triggers a full replay. Polling imports up to 100 MiB of complete JSONL records per file per pass.
A larger input resumes at the last committed newline on the next tick, including
after a restart. A record that cannot fit or a large prefix that must be verified
after an erasure remains deferred. A scheduled
verification checks the entire prefix, including changes away from the tail.
The receipt reports appended files, replayed files, captured JSONL bytes and
the records actually parsed. SQLite sources continue to use online backups.

After artifact deletion, the file keeps its verified digest and byte offset.
A changed file is read back from the external source to verify that boundary
and restore parser context. Only complete new lines enter the archive. Polling
defers this recovery for files over 100 MiB. If the old bytes have changed or
been truncated, the receipt reports `files.deleted_prefix_changed` and the
command continues with the other files. The stored boundary stays available
for a later retry with the original prefix.

Use the event ID returned by search to explicitly view transcript content (search results and open are intentionally content-revealing operations):

```sh
go run ./cmd/minerva --data ./data open --event EVENT_ID
```

## Import your OpenCode and Claude Code history

Run these from the `minerva` module directory. Start with a single Claude JSONL
file if you want a small trial; a whole directory imports all selected transcripts.
Pause active Claude Code sessions first: changing files are rejected during capture.
The original files are not edited. Capture/import retains private local copies.
Claude/Codex imports preserve raw records and expose `text_coverage` in inspect
manifests and import receipts: visible UTF-8 message bytes and excluded segments by
reason. These count normalized message text, not tool/thinking/raw-artifact bytes.
Known leading runtime wrappers and Claude `isMeta` text remain stored but stay out
of P2 and text indexes; genuine text following a closed wrapper stays visible.
Claude and Codex adapters v3 mark standalone agent-board delivery lines as
injected. Claude also recognizes complete teammate notifications. Adjacent author text and Markdown
examples stay visible. Starting a polling owner with v3 re-reads inputs for these providers
whose saved cursor used v2. The original records remain available in storage.
Claude sidechain/agent records and Codex subagent sessions are marked `subagent`
and remain excluded from P2. Codex analysis-channel messages are also excluded.
Claude retains native parent links and the latest selected message. Its P2 source
manifest reads all eligible session events by stored ordinal (event ID breaks
ties), across compact boundaries and missing runtime parents. Each current event
and text part appears once; repeated text in distinct events is retained. Compact
summaries, injected/meta/tool text and subagents keep the same exclusions. Dates
and canonical parent links are unchanged. Existing `visible-parts/2` stores use
this session projection without reimport; Claude source digests/probes change,
while stored captures keep their original pins. Codex still follows its selected
path, using rollout order when an explicit parent is absent.
Imports made before `visible-parts/2` still need reimport for that text
normalization; the session-coverage fix itself requires none. Existing captures
are not rewritten.

Nested symbolic links are skipped without following their targets. `inspect`
reports each as a `skipped_symlink` warning, and import includes the warning count.
An explicitly selected symlink root is still rejected; select its real path instead.

`inspect` and `import` show live progress on **stderr**: discovery, capture, record
inspection, and (for import) artifact storage and event processing. A terminal gets
an animated spinner; redirected stderr gets periodic plain updates. File/byte and
record counts are measured, and elapsed time keeps updating during slow files.
SQLite backup byte totals are left unknown because committed WAL data can change
the final snapshot size. JSON output stays on stdout and remains pipe-friendly.

Use `--progress never` for silence or `--progress always` to force animation.
Progress displays source filenames but never transcript bodies. Ctrl-C cancels
inspection and cleans up the temporary capture.
Go embedders can observe the same updates with `source.WithProgress(ctx, observer)`;
the library itself never prints progress.

```sh
go run ./cmd/minerva inspect --provider claude --path "$HOME/.claude/projects" --progress auto
go run ./cmd/minerva inspect --provider claude --path "$HOME/.claude/projects" --progress never > inspection.json
```

```sh
OPENCODE_DB="$(opencode debug paths db)"
go run ./cmd/minerva inspect --provider opencode --path "$OPENCODE_DB"
go run ./cmd/minerva --data ./data import --provider opencode --path "$OPENCODE_DB" --origin my-mac --space personal

go run ./cmd/minerva inspect --provider claude --path "$HOME/.claude/projects"
go run ./cmd/minerva --data ./data import --provider claude --path "$HOME/.claude/projects" --origin my-mac --space personal

go run ./cmd/minerva --data ./data search --space personal --query "Minerva"
go run ./cmd/minerva --data ./data open --event EVENT_ID
```

Replace `EVENT_ID` with a search result's `ref.event_id`. Keep `--origin` and
`--space` unchanged when reimporting the same installation. Search is literal
token matching: try distinctive words from the original conversation, not a
natural-language question. Separate provider/role filters are optional.

```sh
mkdir -p exports
go run ./cmd/minerva --data ./data export --space personal --to ./exports/personal.jsonl
go run ./cmd/minerva --data ./data backup --to ./backups/first
go run ./cmd/minerva --data ./recovered restore --from ./backups/first --journal ./data/deletions.jsonl
```

Exported JSONL is portable inspection data, not yet a reimportable Minerva format.
Backup/restore provides full recovery. Destinations must be new; the restore journal
must be the trusted current copy. Exports, backups, and imported artifacts contain
private plaintext—use an encrypted volume. Run any command with `--help` or `-h`
for its complete options and safety notes.

Write a belief with `Remember` from a BeliefWrite JSON file (maximum 1 MiB; statement at most 64 KiB), for example:

```json
{
  "space_id": "demo",
  "record_kind": "decision",
  "basis": "unsupported",
  "status": "candidate",
  "statement": "Keep project notes in the documented local notes file.",
  "request_id": "demo-note-1"
}
```

```sh
go run ./cmd/minerva --data ./data memory write --file memory.json
go run ./cmd/minerva --data ./data memory history --id MEMORY_ID
```

`memory write` returns a BeliefReceipt; `memory history` returns belief revisions, including migrated legacy memory. The old `kind`/`source_refs` write format is rejected. Existing legacy data, receipts and backups are preserved; new requests cannot reuse a legacy receipt key. See `memory write --help` for evidence, basis and correction guard rules.

Global `--data PATH` must appear before the command. Default storage is `$XDG_DATA_HOME/minerva`, or `~/.local/share/minerva` when XDG_DATA_HOME is unset. Every command and nested group supports `--help` and `-h`; help is side-effect-free. `delete --artifact ID --confirm` deletes/quarantines the entire captured artifact, not an individual message.

Portable JSONL export is space-scoped and private. It includes canonical records and exact raw event JSON, but not original artifact blob files; canonical export cannot yet be reimported. Use backup/restore for full database and blob recovery. Backup journal/latestness remains the caller's responsibility. Search uses literal AND matching, returns up to 100 results and scans at most 5000 candidates; pagination cursors are not available. Capture limit is 20 GiB and JSONL line limit 16 MiB. `open --raw` emits original event JSON bytes when available; raw event data and raw artifacts are distinct.

## Import a ChatGPT export

Use the official ChatGPT data export (unzip it first). Only `conversations.json`
(and split `conversations-<digits>.json` files) are captured; `chat.html`,
`user.json`, images and other files are ignored.

```sh
go run ./cmd/minerva inspect --provider chatgpt --path <export dir>
go run ./cmd/minerva --data ./data import --provider chatgpt --path <export dir> --origin chatgpt-web --space personal
```

Branches and regenerated answers are kept as sibling events that share a parent;
nothing is flattened or dropped. The branch ChatGPT had selected (`current_node`)
is recorded as the conversation's active leaf; if it is absent or unresolvable,
the leaf is left unset and an `active_leaf_unknown` warning is reported. Content
shapes the importer does not understand are kept as raw parts with an
`unsupported_content` warning. The export format is unversioned and may change.

Voice messages: since importer version 2, the transcript of an `audio_transcription`
part is stored as that part's canonical text, so it can be searched, projected and
cited like typed text.

**Migrating a store imported with the earlier importer:**
1. Re-import the same export. Events with transcripts get a new revision carrying the text. Earlier revisions stay readable, and other events are unchanged.
2. Rebuild the lexical index with `index rebuild`, then rebuild evidence with `evidence build`. Projection version 2 has a new profile ID, so stores still on the old lexical or evidence profile are refused until they are rebuilt.

### Search your ChatGPT export semantically

After importing, build the evidence index and search it from the terminal. Start oMLX on loopback with both the embedding model and the BGE reranker available.

```sh
go run ./cmd/minerva --data ./data evidence build --space personal --embedding-config testdata/embedding/bge-m3-omlx.example.json
go run ./cmd/minerva --data ./data evidence search --space personal --query 'planning a trip to Japan' --embedding-config testdata/embedding/bge-m3-omlx.example.json --rerank-config testdata/rerank/bge-reranker-omlx.example.json --quotes
```

`evidence build` always builds the lexical index and, with `--embedding-config`,
also the vector index; it prints a JSON receipt (generation ids, document and
vector counts, provider usage) and phase progress on stderr. The lexical and vector indexes publish one after another, not
atomically: if the vector build fails, the lexical index from that run may already
be active while the previous vector index stays active. Search needs the
same embedding config as the build. The CLI and stdio default to `rerank-v1`, including when the request specifies `auto-v1`. The loopback reranker scores the union of dense and lexical candidates. Set `candidates_per_route` in its JSON file to choose the top-k from each index (default 50, maximum 500 per index). Scoped evidence search limits both candidate lists before top-k. Missing routes return `route_unavailable`. A failed reranker returns `route_failed` and empty hits. Inspect `coverage.rerank` for the cause. Without
`--quotes` the output contains span references only; `--quotes` adds the exact
text and reveals private content. Copy and edit the example config for another
model: `model_revision` must identify the exact checkpoint, and `query_prep` /
`document_prep` carry instruction prefixes for models that need them.

Data stays local: loopback endpoints (`localhost`, `127.0.0.0/8`, `::1`) are
allowed by default. The `voyage` provider or any other host sends your archive
text (build) or query (search) to a remote service and is refused unless you
pass `--allow-hosted`. As elsewhere, imported text and the index are stored as
plaintext, so keep the data directory on an encrypted volume.

## G3 source projection

These commands live in the laboratory binary, not in `minerva`: `minerva-lab g3 source project`, `source project verify` and `source scope` (same flags and output; see `minerva-lab g3 source --help`).

## Current scope and security

- Supported sources: OpenCode V2 SQLite snapshots (not exports), Codex rollout JSONL, Claude Code JSONL, and the official ChatGPT export (`conversations.json`). Codex metadata databases may be captured but are not interpreted; database-only transcript import is not supported.
- Imports replay from the beginning and are idempotent. A changed capture is reconciled on replay; the adapters do not resume from arbitrary incremental offsets.
- `search` combines lexical matching with token matching only. Semantic (vector) search is the separate `evidence build` / `evidence search` flow and needs an embedding endpoint you run or explicitly allow with `--allow-hosted`.
- The CLI is a trusted, single-owner local capability (`local-owner`) running in-process, with an injectable public policy gate (`minerva.WithPolicyGate`) for host integration. This is not a multi-user ACL system or a security sandbox against hostile code in the same process. There is no remote authentication or provider runtime dependency.
- Captured raw artifacts are retained as plaintext. Protect Minerva data with an encrypted volume and suitable filesystem permissions; do not import sources you are not willing to retain locally.
- Scope uses provider-native IDs plus the explicitly supplied stable origin. Do not rely on automatic private-data discovery: source paths are always explicit.

## Go API

```go
ctx := context.Background()
svc, err := minerva.Open(ctx, dataDir)
if err != nil { return err }
defer svc.Close()
auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
receipt, err := svc.ImportPath(ctx, auth, "claude", "project-origin", "project-space", sourcePath)
```

The public `source.Adapter`, `storage.Repository`, `storage.SearchBackend`, and `storage.BlobStore` contracts permit custom adapters and persistence implementations. The bundled service uses SQLite/FTS5 and a local blob store.

### Evidence search (Go API)

```go
svc, _ := minerva.Open(ctx, dataDir, minerva.WithEmbedder(embedder)) // embedder optional
_, err := svc.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationLexical}) // owner only
_, err = svc.BuildEvidenceIndex(ctx, auth, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationVector})   // needs embedder
res, err := svc.SearchEvidence(ctx, auth, model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок"})
quote, err := svc.OpenSpan(ctx, auth, res.Hits[0].Spans[0]) // hits carry refs, not text
```

An empty `Projection` selects the pinned default. `SearchEvidenceRequest.Strategy` in the Go API picks the ranking; empty means `auto-v1`, which the engine resolves per request to a concrete strategy:

- `dense-only-v1` when the space has an active vector generation or the request pins `VectorGeneration`. It ranks by the vector route alone.
- `hybrid-rrf-v1` only when there is confirmed to be no active vector generation and nothing is pinned. It fuses the exact, lexical and vector routes with RRF (k=60).

A missing pinned generation, an incompatible embedder or a provider failure never silently switches to lexical. `Coverage.Strategy` always reports the concrete strategy and is part of the snapshot. Explicit strategies are `hybrid-rrf-v1`, `dense-only-v1` and `dense-identifier-priority-v1`. The last one is opt-in: it lets at most one span containing all of the query's identifier tokens precede the dense order. That choice rests on the synthetic RU/EN evaluations in `testdata/eval/m0c/README.md`, where dense-only beat hybrid on cross-language queries. An unavailable or failed route is reported in `Coverage.Routes`. Under hybrid it does not hide other routes' hits. Without `WithEmbedder` (and with `minerva.New`, which has no embedder) vector builds fail and the vector route is unavailable. M0b limits: no `Provider`/`Role` filters, no continuation, output budget counts UTF-8 bytes (`utf8-bytes@1`). See `internal/retrieval/README.md`.

### Embedding adapters

Two stdlib-only `embed.Embedder` implementations. Both reject over-long input locally (never truncate), add no prefixes (retrieval applies `QueryPrep`/`DocumentPrep`), return vectors unaltered, never follow redirects, and keep input text, response bodies and key values out of errors. API keys are read from a named environment variable at `New`; errors name the variable only.

- `embed/openaicompat` - any OpenAI-compatible `POST {BaseURL}/embeddings` server (first target: a local oMLX serving `bge-m3-mlx-fp16`, e.g. `BaseURL: "http://127.0.0.1:3999/v1"`). Required config: `BaseURL`, `Provider`, `Model`, `ModelRevision` (exact checkpoint identity), `Dimensions`, `Tokenizer`, `MaxTokens`, `MaxInputRunes`; optional `Normalized`, `QueryPrep`, `DocumentPrep`, `MaxBatchInputs` (64), `MaxBatchBytes` (16 KiB), `Timeout` (60s), `MaxRetries` (2), `APIKeyEnv`, `TruncationTokens`. Neither `truncation` nor `dimensions` is sent: oMLX 0.7.2 silently truncates by default and embeds past the model's position limit with `truncation:false`, so `MaxInputRunes` is a resource limit only, NOT a proof against truncation (Unicode normalisation such as NFKC can expand one rune into many tokens). `TruncationTokens` (8192 for oMLX bge-m3; 0 disables) is the verified guard: it requires every response to report a non-negative token count, accepts a batch whose total is below the limit, re-embeds a batch at or above it one text per request, and rejects any single text at or above it. It is verified only for the pinned oMLX 0.7.2 behaviour (per-input truncation at 8192, usage reported as the sum of post-truncation counts), not for every OpenAI-compatible server. In both adapters `Usage.Calls` counts every HTTP attempt (retries, error responses and discarded batches included) and `InputTokens` sums the valid counts of 200 responses; it is known only when every attempt was a 200 with a valid count, and nil after any transport error, 429 or other non-200 status, invalid response, or sum overflow.
- `embed/voyage` - hosted Voyage AI (`voyage-4`). Config: `Model`, `Dimensions` (sent as `output_dimension`), optional `BaseURL`, `APIKeyEnv` (default `VOYAGE_API_KEY`, required), `MaxInputRunes` (32000), `MaxBatchInputs` (128, max 1000), `MaxBatchBytes` (512 KiB), `Timeout`, `MaxRetries` (3). Sends `input_type` from the embed kind and `truncation:false`. The profile revision is the constant `upstream-unpinned` because the hosted model can change under the same name. **Voyage sends text to a hosted service: use it only on synthetic data unless the owner approves a specific subset.**

Retries (network errors, 429, 500, 502, 503, 504) use exponential backoff from 500ms capped at 30s and honour `Retry-After`; cancellation returns `ctx.Err()`.

## Runner (generation adapter, R1)

`runner` is Minerva's single interface for generative model calls (belief extraction, summaries); embeddings stay in `embed`. R1 delivers the contract plus one HTTP backend:

- `runner` - `Request`/`Result`/`Usage`, `Fingerprint`, the `Backend` interface, `Run` and one common schema-validation stage. It imports no other minerva package. One `Run` is one attempt: no hidden retries and no cache (a replicate is the same fingerprint with a new `AttemptID`). Without a ctx deadline `Run` applies a 120s default. Status is `ok`, `failed`, `cancelled` or `unknown`; refusal, truncation, tool calls, malformed or trailing JSON and oversize output are never `ok`. Unknown usage is `nil`, never zero; `Aggregate` sums known values, counts unknown attempts and rejects negatives and overflow. Token and cost hard caps are not implemented and are rejected as unsupported. Validation covers a documented JSON Schema subset (`type`, `properties`, `required`, `additionalProperties` boolean, `items`, `enum`, `minItems`/`maxItems`, `minLength`/`maxLength`); any other keyword (`$ref`, `anyOf`, `pattern`, `const`, ...) is rejected before any call.
- `runner/openaicompat` - `POST {base_url}/chat/completions`, no redirects, bounded bodies, sanitized errors. The settings' `schema_mode` decides how the model sees the schema: `none` (only the common validation applies), `prompt` (Run appends a fixed, versioned framing plus the canonical schema to the system instructions) or `native` (`response_format` json_schema). Only `finish_reason: stop` counts as success. Model output, schemas and the provider envelope are parsed as strict JSON first (no duplicate members, no invalid UTF-8 or lone surrogates, JSON whitespace only); `MaxOutputBytes` bounds both the raw content and the normalised payload.
- `runner/config` - strict settings file (`provider`, `base_url`, `model`, `model_revision`, `temperature`, `max_output_tokens`, `schema_mode`, `api_key_env`; see `testdata/runner/omlx-chat.example.json`). Non-loopback endpoints need `AllowHosted`, checked before any environment lookup.

Wire dialect fields (part of the profile and its fingerprint; omitted/empty keeps the old fingerprint): `temperature` is optional (absent or `null` = not sent, provider default); `token_limit_param` is `max_tokens` (default; oMLX) or `max_completion_tokens` (OpenAI reasoning models, which reject `max_tokens`) and exactly one is sent; `reasoning_effort` (`^[a-z]{1,16}$`) is passed verbatim and validated by the server. `usage.prompt_tokens_details.cache_write_tokens` is parsed into `Usage.CacheWriteTokens` (nil when absent). See `testdata/runner/openai-gpt6-luna.example.json` for a hosted profile.

CLI backends (claude, codex, opencode) are not implemented yet; their provider names are rejected as unsupported.

### Runner CLI

```
minerva runner run --config FILE --request FILE [--allow-hosted] [--timeout DUR]
minerva runner smoke --config FILE [--allow-hosted] [--timeout DUR]
```

`run` takes one strict JSON request (`task_id`, `attempt_id`, `instructions`, `input`, optional `schema`, `limits{max_output_tokens,timeout_ms}`, `labels`), runs it through `runner.Run` and prints one JSON object (`status`, `error_code`, `profile`, `fingerprint`, `usage`, `actual_model`, `elapsed_ms`, `content_sha256`, `content`; content only when `ok`). It exits 1 unless the status is `ok`. `smoke` sends three fixed synthetic canaries (tiny enum schema, nested extraction-like schema, 17 + 25 arithmetic) and exits 0 only if all pass. Both send text to the configured endpoint: non-loopback endpoints need `--allow-hosted`, the key is read only from the env var named by `api_key_env`, and neither command opens a data directory. Example (local oMLX): `go run ./cmd/minerva runner smoke --config testdata/runner/omlx-chat.example.json`. Tests use `httptest` only; behaviour against real providers is untested.

## Extraction jobs (`extract run|status|queue|resume`)

```sh
minerva extract run --space s --scope-file scope.txt --config extract.json --ledger L1 --max-calls 200 --report out.json
minerva extract status --space s --job JOB_ID
minerva extract queue --space s --job JOB_ID
minerva extract resume --space s --job JOB_ID
```

`queue` reports operational eligibility and ledger totals (`extract-queue/1`,
`quality_checked=false`); use full `status` for pilot and final quality checks.
Schema 12 stores each exact full window-set JSON once, with capture references;
guards, semantic digests, wire bytes and accounting retain their identities.
Opening a writable store migrates schema 11 in one transaction. Read-only commands
refuse an older schema, and older binaries refuse schema 12. For an existing live
run, keep its pinned binaries until it finishes, then migrate a consistent copy
with adequate free space and retain the original store for rollback. This does
not compact the database file or run VACUUM.

`extract.json` is `extract-config/1`: `version`, `runner_config`, `prompt_file`, `schema_file` (paths relative to the config), `segment_bytes`, `source_namespace`, `limits{max_input_bytes,max_output_bytes,max_output_tokens}`, `budget{mode,max_calls_per_work,max_unknown_attempts?}`, optional `time_zone`, `time_binding_sha256`, pinned version fields and a declared `freeze` object. A job's identity is the hash of the pinned content (`ExtractionConfig.ID`), not of the file. Metered budgets add `--price-table` (`price-table/1`: per runner profile `reported_usd` or `rates` in pico dollars per million tokens, where cache read/write tokens are subsets of input tokens, plus a fixed `reserve` valid for stated request limits) and `--max-usd`. `status` opens the store read-only (no lock, migration or lease recovery) and refuses a schema that needs migrating. Output is one JSON report on stdout; exit 0 ok, 1 failure, 2 refused before admission, 3 report written with holes. `--concurrency K` accepts 1–32, default 1: bounded parallel generation, then serial apply in fixed window order. A group buffers at most K outcomes; it waits for its slowest call before applying. Workers share the existing job session and keep per-attempt accounting. Temporary reserve pressure is retried after the active group settles; a genuinely exhausted cap stops new dispatch. Cancellation joins dispatched calls before closing the job session; unknown reserves remain held. Paid retry and replacement flags are not available; unknown flags are rejected before the store is opened.

The eval Go driver can opt into `morpheus.DriverConfig.RetryUnknownTransportOnce`
with a metered job whose pinned `Budget.MaxCallsPerWork` is exactly 2. It repeats
only a first `unknown/transport`, using the same captured bytes, guard and runner
fingerprint and a new attempt ID. Deadlines, cancellation, expired leases, failed
calls and refusals are not repeated. A second unknown remains a hole; restart
cannot create a third attempt. This option is not enabled by the extraction CLI,
the LME dev runner or agent follow-up.

The first unknown reserve stays held and counts against the cap while the retry
needs its own reserve. Known retry cost is settled separately; held reserve is
conservative consumed budget, not a confirmed provider bill. The report records
admitted retries as `counts.transport_retries` when nonzero, and remaining unknown windows under
`counts.by_class.unknown`. Reports without retries retain their existing encoding.

## Reranker adapter

`rerank/httprerank` implements `rerank.Reranker`. With `"provider": "omlx"` it targets a local oMLX server (audited: 0.7.2) serving `BAAI/bge-reranker-v2-m3` over `POST {base_url}/rerank`; `rerank/config` reads a strict settings file (see `testdata/rerank/bge-reranker-omlx.example.json`; non-loopback endpoints need `AllowHosted`, checked before any environment lookup). The server silently truncates each (query, document) pair at `min(max_length, tokenizer_limit)` tokens, so the adapter always sends `max_length = max_pair_tokens`, accepts a request group only when `usage.total_tokens` is a valid integer strictly below it (then no pair was truncated), splits a failing group in halves, and rejects a single pair at or above the limit with an error naming only its index. Missing or invalid usage is an error ("cannot verify truncation"). There are no hidden retries and no redirects (at most 2N-1 requests for N documents; the initial grouping policy `bytes-greedy/1` is pinned in the profile's adapter version); scores come back in input order, each in [0,1]. `Usage.Calls` counts every HTTP attempt including discarded split groups; `TotalTokens` is the sum of valid reported totals and nil when any attempt failed or lacked a count. For `omlx` the proof is valid only for an audited combination: New accepts only the XLM-R `tokenizer.json` revision of bge-reranker-v2-m3 with framing `xlmr-pair/1`, tokenizer limit 8192 and `;omlx:0.7.2` in `model_revision` (anything else is rejected as unsupported; a smaller `max_pair_tokens` is allowed), and the response must name the requested model. Query and document byte caps are fixed (4096 and 8192) and recorded in the adapter version. Tests use `httptest` with a simulated server only; real-server behaviour is untested here.

`"provider": "http"` is for another server with the same `POST {base_url}/rerank`; no server version is pinned. The checked case is [Infinity](https://github.com/michaelfeil/infinity) 0.0.80 on Linux, see `testdata/rerank/bge-reranker-infinity.example.json`. Start it with `INFINITY_LENGTHS_VIA_TOKENIZE=true`: otherwise its `usage` counts characters and truncation goes unverified. It truncates at `tokenizer_limit` and its count leaves out the special tokens, so keep `max_pair_tokens` below that limit: the difference (192 in the example) must cover what the server undercounts per pair (at most 6 tokens over 18150 measured synthetic pairs). The adapter does not check this for you.

In the Go API, search integration is opt-in through `WithReranker(r, searchProfile)` together with `WithEmbedder(e)`. The binding is validated before opening storage. `rerank-v1` requires dense and lexical candidate routes; `dense-rerank-v1` requires only dense. Candidate K and maximum pairs belong to the hashed search profile. Candidates are deduplicated by exact span, opened from current authorized canonical sources, checked before sending text, and checked again after scoring. Failures return empty hits without fallback. Reranked hits include the raw model `score`, including zero. Other strategies omit it. Scores sort descending with a canonical span-key tie break, then the usual output prefix budget applies. `auto-v1` remains unchanged. `Coverage.Rerank` records candidate/drop counts and provider usage; `Coverage.SearchProfileID` binds the configuration. An optional `WithRerankObserver` receives submitted span refs without text for evaluation; callbacks must be concurrency safe and cannot reenter the service.

`minerva-lab eval --retrieval` supports both strategies. Real runs require `--reranker-config testdata/rerank/bge-reranker-omlx.example.json` (loopback only); `B3-contract` uses a fake without measuring quality. The eval candidate policies are fixed at dense 50 + lexical 50 / max 100, or dense 50 / max 50. Reports separate candidate-pool support, final budgeted hits, complete-adapter latency, and reranker usage including discarded requests. `B3-qwen` uses the audited native 4096-dimensional Qwen3-Embedding-8B-4bit-DWQ profile in `testdata/eval/m0c/qwen-omlx.example.json`, with `normalized=false` and a fixed query-only conversation-retrieval instruction. Quantized output is not reliably unit length; cosine uses the original finite, nonzero vectors, without rescaling or weakening the unit-norm check for other profiles. Example requiring no provider:

```sh
go run ./cmd/minerva-lab eval --retrieval --profile B3-contract --strategy rerank-v1 --suite testdata/eval/m0c/manifest.json --output /tmp/minerva-rerank-contract
```

There is no standalone rerank command. Voyage reranking is not implemented (the provider is rejected); a Voyage **embedder** may be paired explicitly with the local BGE reranker.

## Development

```sh
make fmt vet test race build build-check portability vuln
```

The workflow under `.github/workflows` is for this module as a standalone checkout.
If the enclosing Aluna directory becomes the repository root, its root workflow
must invoke these checks with `minerva` as the working directory.

## Belief index and Recall

Evidence planning streams a `minerva.chunk-manifest/v3` digest and count, including
for stores above 100,000 chunks. It does not retain a complete chunk list. Existing
v1 and v2 build pins must be replanned. Delta builds rehash the affected ranges of event IDs. The polling owner verifies active receipts daily.
SQLite uses automatic PASSIVE checkpoints and limits the retained WAL to 64 MiB
after reset; a reader can still pin a larger active WAL.

Canonical `Remember`/`Revise` writes do not automatically rebuild projections.
The CLI builds the belief vector index through the same native API:

```sh
go run ./cmd/minerva --data ./data memory index build --space personal --embedding-config local.json
```

This command requires an explicit loopback embedding profile and sends active belief text to that local service. It replaces the active derived generation, preserving canonical beliefs and evidence; hosted endpoints are refused before opening the store. Output contains generation/profile IDs, kind/state, document/vector counts and elapsed milliseconds.

Build a separate belief generation, then recall current canonical Statements:

```go
_, err := svc.BuildBeliefIndex(ctx, auth, model.BuildRequest{
    SpaceID: "personal", Kind: model.GenerationBeliefLexical,
}) // owner only; use ExpectedActive to replace an existing generation
res, err := svc.Recall(ctx, auth, model.RecallRequest{
    SpaceID: "personal", Queries: []string{"editor preference", "тема редактора"},
})
```

The read CLI uses native JSON request files so questions and refs need not appear
in command arguments:

```sh
cat > recall.json <<'JSON'
{"space_id":"personal","queries":["editor preference"],"max_items":8,"max_tokens":16384,"strategy":"auto-v1"}
JSON
go run ./cmd/minerva --data ./data memory recall --request recall.json
# With an idle store, add --embedding-config matching.json --rerank-config reranker.json.
cat > evidence.json <<'JSON'
{"ref":{"kind":"belief","id":"BELIEF_ID","revision":1},"max_items":20,"max_bytes":16384,"max_depth":8}
JSON
go run ./cmd/minerva --data ./data memory evidence --request evidence.json
cat > span.json <<'JSON'
{"event_id":"EVENT_ID","revision":1,"part_index":0,"utf8_start":0,"utf8_end":100}
JSON
go run ./cmd/minerva --data ./data evidence open --request span.json
```

Replace `BELIEF_ID` with a recall ref and the span fields with an evidence span.
Each command emits `{"result":<native result>,"elapsed_ms":N}`; refs, time precision,
coverage, cursors and truncation retain their public API meaning. Short handles
are assigned by the caller. Errors are nonzero and redact request/source/provider
contents; no progress is printed. Results and request files contain private text.
Semantic reads use the active owner’s adapters, or the matching embedding and loopback rerank configs when standalone. Hosted query embedding requires `--allow-hosted`.
Request files must be regular JSON files up to 1 MiB, with no unknown fields or
trailing JSON. `--help` documents native budgets and defaults.

These commands use `OpenReadOnly`: an existing idle, checkpointed current-schema
store, held under its existing shared lock against writers. No directory/file
creation, blob opening, WAL/SHM creation, migrations, recovery or deletion replay.
A live writer, nonempty WAL/journal, old schema or pending deletion policy is
refused; close/recover the writable service before invoking tools. Public
`OpenReadOnly` accepts the same retrieval options as `Open`; SQLite rejects writes.
Belief-index construction still uses the public Go API above.

`minerva --data ./data serve --stdio --embedding-config matching.json --rerank-config reranker.json` keeps that
read-only session open until EOF or SIGINT/SIGTERM. It first emits
`{"ready":"minerva-read/1"}`, then accepts one JSON object per line (up to 1 MiB):
`{"id":1,"method":"memory.recall","params":{"space_id":"personal","queries":["editor preference"]}}`.
Methods are `memory.status`, `memory.recall`, `memory.evidence`, `evidence.open`, `evidence.search`,
`source.search`, `source.around`, `source.timeline`, `node.list` and `node.open`.
Params use the native request types; evidence search also accepts
`quotes` and returns the existing evidence-search CLI shape. Replies carry the
same positive `id`, `result` and `elapsed_ms`, or a fixed `error` code. Requests
run sequentially with a default 5m timeout (`--timeout`). In standalone mode, close the session before
opening any writer. The ownerbench harness can reuse it with `--transport stdio`;
`--transport cli` keeps the previous process-per-tool path for comparison.

Go hosts can attach to a running owner with `ownerclient.Open(ctx, data)` and
call `SearchEvidence(ctx, model.SearchEvidenceRequest{SpaceID: space, Query: text, MaxItems: 5, MaxTokens: 1500})`.
Hosts can also call `FindOwnerContexts`, `ContextOverview`, and `WriteOwnerMark` with their corresponding model requests. Attaching a mark requires an imported source revision and a session ID for attribution.
For area navigation, open the window client with `ownerclient.OpenForAgent(ctx, data, "aluna")` when its MCP uses `--agent aluna`. A reader can pass its cursor between those two entry points.
`context_find` without a selector lists each visible area once, with its shortest path, visible parents and `primary_parent_id`. Pass `next_cursor` back as `cursor` with the same arguments.
`area_tree` (RPC `area.tree`, Go `AreaTree`) takes `area_id`. Its default `neighbors` view includes direct counts and a ready-to-insert Russian `block` of up to 1000 estimated tokens, including continuation. Use `view:"items"` for direct records. Both views accept `limit` (default 12, maximum 50) and `cursor`. On `area_cursor`, restart at the first page. In the items view, `placement.area_id` is the current home. A legacy item starts at `placement_version:0` with null actor and basis. Newly placed items start at version 1. A moved item also reports its previous home when visible. Both views include visible tags on each returned row. Editing a tag preserves an items cursor. A change to the visible list or its displayed titles requires a fresh cursor.
`memory_memo` (RPC `memo.read`, Go `ReadMemo`) accepts one of `context_id`, `context_name` or a root-to-area `path` of literal segments. For example, `{"path":["Компания/Юг","API"]}` reads the global and selected memos in full when the MCP space is configured. The per-section budget is soft.

A window requests `view:"window"` on open, at selection and before a turn. It gets the full memos, `ancestor_outline.block` (up to 1000 estimated tokens), `outline_heads` (all visible ancestor pin coordinates), and `surface_context_ids` (active first, then every visible ancestor once). Only the block goes into the prompt as the ancestor memo listing. Open a header with its exact `path`; an unreachable root or a path too long for one page uses the visible area's `context_id`. Read the next page with `view:"outline"`, the same area and `cursor`. Pass the last delivered window snapshot's `outline_heads` as `known_outline` for changed headings, including entries beyond the first page. To page through changes only, repeat that baseline. Missing heads are removals. Track delivered full text separately from headings and advance the baseline after successful delivery.

Use `tag_edit` (RPC `tag.edit`) for an area, note, task, project note or conversation. For example, pass `{"kind":"area","id":"<area_id>","op":"tag","tag":"rust","source":{"kind":"self"},"request_id":"tag-rust-1"}` with the MCP server's default space. To remove the assignment, use `op:"untag"` and a fresh request ID. The receipt records the actor, basis and whether the assignment changed. Repeating the same request reproduces the receipt. For a conversation marked in several areas, pass `context_id` to select one binding.

Use `tag_find` (RPC `tag.find`) with `{"tag":"rust"}` or a returned `tag_id` to list distinct visible objects across the space. It returns `total`, `items` and an optional `next_cursor`. The default page size is 12, maximum 50. A tag ID from a visible project also resolves to the shared tag, including after an area merge. Renaming a scoped tag or removing a conversation mark in one area preserves the assignments in other areas.

To move a note, task or project note, call `area_move` (owner RPC `area.move`, Go `MoveAreaItem`). For example, with a configured MCP space and named agent, `{"kind":"note","id":"…","to_area_id":"…","expected_placement_version":1,"request_id":"move-17","source":{"kind":"self"}}`. A version conflict reports `current_area_id` and `placement_version`. Confirm the new home still makes sense before retrying. A lost reply can be replayed with the identical request. Moving preserves the content revision and task history. At first creation in an area, `memory_note` and `project_note_write` accept an optional `placement_source` (self by default, or an exact owner message ref). This records who chose the home and why.

Use the active `context_id` in `task_list` / `ListTasks` (including the total) and `context_overview`. Pass `surface_context_ids` as `context_ids` in a single `SurfaceCards` call with one result budget. For a conversation-wide attachment use the journal event of the selection with `LookupJournalEvent` and `WriteOwnerMark`. Retry a pending event using its original area and event even after another selection. A repeat preserves the original live mark and evidence.

Each hit contains exact quotes in `Spans` with their source references. Use a context with a deadline and close the client after use.

To share one store between agents, run `minerva --data ./data owner` in a foreground
terminal. In another terminal start `minerva --data ./data serve --stdio` for
each agent. They use the same JSONL interface and the owner handles all requests
through a Unix socket (0600). The owner opens the writable store, including schema
migrations and recovery. Supply its optional project map and local embedding and rerank
configurations at startup. Explicit client config files must match the owner's.
Stop the owner with Ctrl-C before using standalone import or other writer commands.
The idle-store mode of `serve --stdio` remains available after the owner stops.

To keep evidence searchable as main sessions grow, start the owner with the
same roots, origin and space used for the initial import. Select each source independently. Add `--aluna-root ~/.local/share/aluna/sessions` to ingest harness journals while the owner is serving. For the standard initial import:

```sh
minerva --data ./data owner --space owner --origin mac \
  --claude-root "$HOME/.claude/projects" --codex-root "$HOME/.codex/sessions" \
  --embedding-config ./testdata/embedding/bge-m3-omlx.example.json \
  --rerank-config ./testdata/rerank/bge-reranker-omlx.example.json
```

Polling starts immediately and repeats every minute. Each pass commits complete
JSONL records for canonical reads and literal source search. At startup and on
the first poll due after each five-minute interval, the owner checks the durable
index state and publishes pending lexical and vector updates in order. Unchanged
indexes keep their generations. New chunks go to the configured loopback embedding
service. If vector indexing fails, lexical results remain available. The next
scheduled check or owner restart retries from the committed store. A slow pass
queues one follow-up. The log records entry into and exit from catch-up by opaque input ID. The owner also restores a missing socket on its next tick.

Use `minerva --data ./data memory status --request status.json` to inspect the
context boundary for an imported branch. The request requires `space_id` and
`conversation_id`. Optional `leaf_id` selects a fork instead of the current tip.
The result reports the nearest Claude compact boundary/summary, Codex
`compacted` record, or OpenCode `compaction` part on that ancestry. OpenCode
imports have no selected tip. Without an explicit tip, a bounded lookup in the
last 512 inserted events reports an observation with `scope=session`. This part
records the compaction signal. It cannot establish which input the host retained. The preserved segment contains the readable current references
named by the source, without asserting that intervening messages are in the
model's input. Missing endpoints are omitted. Accuracy is `partial` for an
observed marker and `unknown` otherwise. A missing or deleted ancestor or the 32768-event
branch inspection limit has an explicit reason. Other providers return
`unsupported_provider`. No model call or index is required.

The server uses `OpenReadRuntime`: the first cosine query loads the entire
requested generation's float32 vectors, row IDs and norms into RAM, one generation
per kind (belief and evidence). This first load is included in request timing;
later requests reuse it. Canonical text, permissions and current heads remain in
SQLite and are checked as before. Cosine precision and the 512-candidate retrieval
limit are unchanged; no ANN or quantization. At a tied k boundary RAM chooses
the smallest row IDs; vec0's previous boundary choice was unspecified. Other
metrics keep the SQL path. `OpenReadOnly` keeps the SQL scan for comparison.

`belief_vector` additionally requires `WithEmbedder`. `ActiveBeliefGeneration`
returns the generation ID for replacement. The separate whole-Statement projection
has a 64 KiB default limit; it fails on oversized or unverified input instead of
publishing a partial index. No source chunk manifest is accepted for belief builds.

Recall defaults to active/disputed/completed current heads, full text plus
attribution, basis, scope, validity dates and correction refs. Use `Evidence(ref)`
for citations. Position/distance is unknown in this version; historical mode,
non-belief kinds and continuation are rejected. Output budgets count serialized
item UTF-8 bytes including metadata: defaults 20 items / 8192 bytes, maxima
100 / 65536. Up to eight queries of 2 KiB share that budget.

The Go API’s auto strategy uses dense belief retrieval when a belief-vector generation exists; otherwise
it uses available lexical/vector belief routes with RRF. Explicit dense-only and
hybrid RRF are supported. Explicit `dense-rerank-v1` and `rerank-v1` use the same
`WithReranker(r, searchProfile)` binding as evidence search; auto never selects them.
Each unique query gets a separate profile-bounded pool and reranker call. Candidates
are current authorized whole Statements in the requested status set. Within each
query they sort by score, ties by MemoryRef; across queries their ranks are fused
with RRF (k=60). Missing mandatory routes or provider failures return no items and
never fall back. At most 512 fused candidates reach final output preparation.

The shared output budget skips an oversized whole item and considers smaller
later ones. Freshness/protection cuts on an empty result yield `partial_index`;
`budget_exhausted` describes an actual output budget cut. Rerank coverage counts
(query, MemoryRef) pairs, including status drops, and sums only fully known usage
fields. The optional source-span observer does not run for Recall. Identifier
priority remains unsupported; source SearchEvidence stays separate. Coverage
reports failed, unavailable, bounded and lagging routes and checks canonical
access/freshness before provider submission and output. A changed memory/control
watermark clears the response. See [retrieval contracts](../internal/retrieval/README.md).

For example, with `WithEmbedder(em)` and `WithReranker(rr, profile)` configured,
build a `GenerationBeliefVector` generation and request
`RecallRequest{SpaceID: "personal", Queries: []string{"editor preference"},
Strategy: model.StrategyDenseRerankV1}`. The profile's `CandidatePolicy` must match
that explicit strategy. This shares provider configuration, not source generations.
No real-provider quality or performance claim is made by the synthetic tests.

### OpenAI Batch extraction

Use `provider: "openai-batch"` in runner settings (same fields as
`openai-compatible`, native schema only). Its profile and adapter version are
separate, so pin a **Batch** tariff in the price table. Synchronous `extract run`
refuses a Batch profile before admission.

```sh
minerva --data ./data extract batch prepare --space s --scope-file scope.txt --config extract-batch.json --ledger L-batch --max-usd 40 --price-table batch-price.json --batch-dir ./batch-001 --queued-input-tokens 1000000
minerva --data ./data extract batch submit --batch-dir ./batch-001 --config extract-batch.json --price-table batch-price.json --allow-hosted
minerva --data ./data extract batch poll --batch-dir ./batch-001 --config extract-batch.json --price-table batch-price.json --allow-hosted
minerva --data ./data extract batch collect --batch-dir ./batch-001 --config extract-batch.json --price-table batch-price.json --allow-hosted
```

`prepare` records work and captures a shard without credentials, API calls,
attempts or reservations. Its JSON summary shows worst-case reserve and a
conservative input-token bound (JSONL bytes + 512 per request). Set
`--queued-input-tokens` to the model's available queue quota after other batches.
The shard fits the current free native cap, 256 requests and 16 MiB by default;
`--batch-max-requests`/`--batch-max-bytes` may raise those to 50,000/200 MB.
Use a new directory and the returned `--job` ID for each next shard after the
previous shard is admitted. Plan/request/result files contain private plaintext
and use mode 0600; they are outside canonical source deletion handling.

`submit` reserves the whole shard before uploading source text. A saved submit
intent precedes remote creation. After a lost reply, repeating submit only finds
and binds the existing batch; ambiguous/no matches keep money held. No phase
repeats a paid generation automatically. Queued claims survive lease expiry.
Polling opens no canonical database and can overlap an import. Prepare, submit
and collect require the store writer; submit holds it only through admission
and upload/create, never while waiting for generation.
Poll externally about every 10 minutes (completion can take up to 24h), then
collect each terminal shard immediately. Collect downloads both result files,
accounts completed requests once, releases explicit unexecuted `batch_expired`
rows and failed input-validation batches at zero, and holds unknown/missing rows. It validates and applies through
the same native Morpheus path. `extract status --space s --job JOB` reports holes
and native ledger totals. The native store records and caps each attempt locally. Reports only read totals;
independent databases have independent caps and require no external allocation or settlement.

### Interrupted imports

Cancellation preserves committed batches. A failed or abandoned running import
keeps its provider/origin `import_unsettled` for extraction. Replay the same
selected source bytes with the same provider, origin and adapter to completion,
then explicitly acknowledge that replay:

```sh
minerva --data ./data import --provider claude --path ./session.jsonl --origin laptop --space personal
minerva --data ./data import recover --space personal --run run-broken --completed-run run-replay
```

Recovery requires owner authority and a later `completed` run with the exact
snapshot fingerprint, including adapter version. It marks the original run
`recovered`, preserves its partial counters and audits both IDs atomically.
Events and deletion state are preserved; repeating recovery is a no-op.
An unrelated successful import does not clear a broken run. Pause long imports
between source files when another command needs the store writer.

Temporary Batch poll/collect transport failures and HTTP 408/429/5xx responses
return `error.code=batch_fetch_retryable`. Hosts may retry that same fetch after
backoff; partial downloads remain temporary and no results are applied until
both files have downloaded successfully. An uncertain submit is resolved through
its saved intent and `Find`, never a new automatic generation.

### Project and day navigation

`node list --request FILE` and `node open --request FILE` browse metadata through
the same read-only opening. The stdio methods are `node.list` and `node.open`;
the Go methods are `ListNodes` and `OpenNode`. No model or embedding is called.
The tree is root → project/unassigned → workspace → source → day. A source is a
canonical conversation ID, including a document or provider session.

Projects come only from an explicit optional `--project-map FILE`, loaded once
by `serve --stdio` (Go: `WithProjectMap`). Without it all sources are unassigned.
Map files are strict UTF-8 JSON up to 1 MiB:

```json
{"version":"owner-project-map/1","projects":[{"id":"aluna","label":"Aluna","aliases":[{"origin":"mac","cwd_prefix":"/Users/example/work/aluna"}],"source_ids":["conv_EXPLICIT"]}]}
```

IDs are stable owner names, independent of labels. Explicit `source_ids` win;
otherwise the longest literal origin/CWD prefix wins on a `/` boundary. There
is no glob, filesystem lookup or inferred repository name. A session whose CWD
changed stays unassigned/mixed unless explicitly mapped. Empty CWD stays unknown.

For example, save this request as `nodes.json`:

```json
{"space_id":"personal","parent":{"kind":"root"},"limit":50,"zone":"Europe/Moscow"}
```

```sh
go run ./cmd/minerva --data ./data node list --request nodes.json --project-map project-map.json
```

List returns `{items,total,offset,limit,truncated}` under the usual `result`
wrapper. Pass an item's `ref` unchanged as `node` to open, or as `parent` to list
its children. Open returns `{node,children}`. Only list defaults to root; invalid
or missing refs never become global queries. Optional `provider` applies before
counts. Paging uses nonnegative `offset` and default 50/max 200 `limit`.

Nodes contain labels, source counts and provider counts, with explicit
`mixed_sources` and `unknown_workspace_sources`. Source nodes add provider,
origin, workspace metadata and assignment (`override`, `alias`, `unassigned`).
Source/day opens add `record_count` and first/last current `anchors` for
`source.around`; records include tools/runtime, not just dialogue messages.
These results reveal titles and paths, but no transcript or state text.
Uncomputed byte/time totals are omitted. Root/project/workspace reads inspect
conversation metadata only. Source/day reads date fields only within that source.

Day refs include `source_id`, `day` and `zone`. Instants use the requested IANA
zone (default UTC); source-day precision retains its literal date. Unknown times
and upper bounds (`not_after`) form the `unknown` day. Days are leaf views, not
new source entities. Project/day scoped search is deferred; a source ID already
works as `scope.conversation_id` in source/evidence search.

### Source navigation

`source search`, `source around` and `source timeline` accept `--request FILE`
(strict JSON, up to1MiB), and return `{result,elapsed_ms}` through the same idle
read-only opening as the memory tools. In `serve --stdio`, methods are
`source.search`, `source.around`, `source.timeline`, with the request as `params`.
They do not load vectors or call a model. Each supports `--help` and `-h`.

```json
{"space_id":"personal","text":"RFC-014","scope":{"memory":{"kind":"belief","id":"BELIEF","revision":1}},"limit":20}
```

The MCP flag `--space NAME` supplies a default for tools with a `space_id` argument. An explicit argument overrides it. Literal `source_search` (native `source.search`) accepts `order: "oldest"` or `"newest"` for event time, with undated matches last. Omit it to rank by BM25.

Both `search --tier` and the `source search` request field `tier` accept
`all` (default), `short` and `long`. For messages eligible for the heap, a receipt for the current revision means long. A new or revised message awaiting a receipt is short. An explicit `all` also returns matching tool and system records, with the tier field omitted for those records.

Search uses the existing literal FTS5 AND tokens. `scope` selects one of
`conversation_id`, `source:{event_id,revision}` or `memory:{kind,id,revision}`.
Memory scope follows the exact revision and its premises to verified source
conversations; several form a union, reported as `scope_conversations`. Unusable
anchors fail; they never become a global query. Optional `workspace_prefix` in
scope matches the stored CWD itself or a descendant, case-sensitive on a `/`
boundary. No project mapping, glob or path expansion. `provider`/`role` narrow
search and timeline. A `scope.source` ref names the current revision.

For semantic search inside these conversations, `evidence.search` in
`serve --stdio` accepts the same `scope` object (also available in the Go
`SearchEvidenceRequest`). It requires a conversation/source/memory anchor;
`workspace_prefix` is an additional restriction. Scoped auto always selects
`dense-only-v1`, with no FTS/global fallback when vectors are unavailable.
Explicit other strategies are rejected. Chunks are selected before cosine top-k,
using cached vectors when loaded or reading only the selected vectors otherwise.
The matching embedding config is required; spans and optional quotes keep their
existing format. Provider/role/time filters belong to source navigation only.
For example, stdio params:

```json
{"space_id":"personal","query":"Что обсуждали про архитектуру?","scope":{"source":{"event_id":"EVENT","revision":1}},"quotes":true}
```

```json
{"span":{"event_id":"EVENT","revision":1,"part_index":0,"utf8_start":200,"utf8_end":400},"before":5,"after":5,"max_bytes":16384}
```

Around opens the message at the cited revision, then its confirmed neighbors
in the same branch. It accepts `ref:{event_id,revision}` or an exact `span`.
Small messages open completely; a large cited part gets a window centered on
that span. Returned parts retain exact offsets and `total_bytes`; the message
has `total_parts` and `truncated`. Ref-only large messages start at byte zero.
The anchor gets the byte budget first, then closest neighbors alternately, with
results in conversation order. If the selected path lacks the exact anchor,
the page shows the anchor and any confirmed ancestors. `before_boundary` and
`after_boundary` show where the next link is unavailable or unproven, or where
the selected path follows a different branch. When a parent has several saved
revisions, its link is usable if the child's observations identify exactly one.
Both neighbor counts zero default to 10 each, maximum 50 neighbors plus the anchor.

```json
{"space_id":"personal","scope":{"conversation_id":"CONVERSATION"},"order":"branch_back","before":{"event_id":"EVENT","revision":1},"limit":20}
```

Use `branch_back` to read older messages on a branch, newest first. Omit `before`
to start at the selected leaf. To continue from an Around result, pass its oldest
returned ref as `before`. On later pages, pass `next_before` as `before`. This
continues from the exact reference even when the selected branch changes.

```json
{"space_id":"personal","scope":{"conversation_id":"CONVERSATION"},"from":"2026-11-01T00:00:00+03:00","until":"2026-11-08T00:00:00+03:00","limit":20,"max_bytes":16384}
```

To continue a session after compaction, read pages from newest arrivals to oldest:

```json
{"space_id":"personal","scope":{"conversation_id":"CONVERSATION"},"order":"session_back","limit":20}
```

Use the compact boundary reference from `memory status` as `before` to start
immediately before the marker. Omitting it starts at the end of the session.
Pass `next_before` as `before` to read an older page. This order includes
undated messages and forks in the named session. Schema 15 positions are preserved. Each newly
observed event then gets the next session position in adapter stream order.
Replays and edits keep its place. A late historical fragment appears at the top
with its original source time. A returned span opens the
exact quote. A clipped message carries its full event reference.

The default timeline lists current raw messages, sorted by source time then event ID.
It requires one conversation/source/memory anchor: dates or a workspace prefix
alone are rejected, avoiding a scan of every message in the store.
Bounds are inclusive/exclusive; instants are exact and source days match as
calendar intervals in the first bound's fixed offset (UTC when no bounds).
Unknown/not_after are excluded; day precision is preserved as `source_time`,
never invented `occurred_at`. Timeline defaults to20 messages, maximum100.
Around/timeline default to16KiB text, maximum64KiB. Search/timeline scan at most
5000 candidates. Limit/byte/scan truncation is explicit; narrow the period/scope
for more detail. Global dense search and memory recall keep their existing behavior.
