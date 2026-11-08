# CLI runner backends (R2)

Backends: `runner/cli/claude`, `runner/cli/opencode`, `runner/cli/codex`. All run through
`runner/proc`: fixed argv (no shell), absolute binary, prompt on stdin, fresh empty 0700 working
directory (also `TMPDIR`), removed afterwards, env allowlist (`PATH HOME USER LOGNAME LANG LC_ALL`,
`TERM=dumb`, plus the owner-named `PassEnv`), own process group killed on timeout/cancel
(SIGTERM, then SIGKILL after 2s grace; SIGKILL also reaps stragglers), stdout capped at 8 MiB
(`output_too_large`), stderr never returned (only byte count, sha256 prefix, class).

Every backend is hosted: construction needs `AllowHosted=true` (else `runner.ErrHosted`), runs
`<bin> --version` once and requires the exact pinned version token (else `runner.ErrUnsupported`
with the observed text). `Limits.MaxOutputTokens` is unsupported (no process is started).
Profile: `BaseURL=cli:<name>`, no temperature, `AdapterVersion=<adapter>/1;client=<ver>;isolation=<profile>`.

Outcome mapping: not started -> failed/transport, provider_requests 0; ctx cancelled -> cancelled;
timeout after start -> unknown; exit != 0 -> failed/transport (stderr fingerprint only);
exit 0 with unparsable stdout -> failed/malformed_response (the process finished, nothing usable).
Usage: tokens only when reported, `provider_requests` always nil (a CLI may make several), cost
unknown; `cli_reported_usd_equivalent=<n>` goes into `Diagnostics.Detail` only. `InputTokens`
is the total prompt size: cache read and cache write tokens are subsets of it (also reported
separately), so pricing must never add them on top.

## Exact argv

| Backend | Isolation profile | Client | argv (prompt on stdin) |
|---|---|---|---|
| claude-cli | `claude-2.1.319-safe/1` | 2.1.319 | `-p --safe-mode --output-format json --model M --system-prompt S --tools "" --strict-mcp-config --mcp-config {"mcpServers":{}} --disable-slash-commands --permission-mode dontAsk --permission-prompts none --no-session-persistence --no-chrome --json-schema SCHEMA` |
| opencode-cli | `opencode-2.2.0-denyall/1` | 2.2.0 | `run --standalone --format json --model openai/ID` plus env `OPENCODE_CONFIG_CONTENT` (deny-all permissions, no plugins/instructions, update disabled) |
| codex-cli | `codex-0.164.0-readonly/1` | 0.164.0 | `exec --ignore-user-config --ignore-rules --ephemeral --skip-git-repo-check --sandbox read-only --color never --json --output-schema WORKDIR/output-schema.json --model ID -c web_search="disabled" -` |

`S` replaces (does not append to) the Claude Code system prompt; empty instructions use a fixed
replacement text. Schema modes: claude and codex native (`structured_output` / last agent
message), opencode prompt mode (Run appends the schema). Codex and opencode have no system-prompt
flag: instructions are prepended to the stdin prompt. Models: claude any alias/name; opencode
`openai/*` and `anthropic/*` only; codex OpenAI ids only (`gpt-*`, `o<N>*`, `codex-*`, `chatgpt-*`).

## NOT proven by unit tests (fake executables only)

- That the real CLIs honour isolation: no user hooks, plugins, CLAUDE.md/AGENTS.md, MCP, skills,
  managed-policy hooks, no transcripts or session files written, no tool use. Claude `--safe-mode`
  keeps admin-managed settings; codex `--ignore-user-config` keeps auth and does not promise to
  disable all hooks/instructions; `read-only` is not "no tools".
- Claude: `--tools ""` together with `--json-schema` still yields `structured_output` (the schema
  is delivered through an internal tool); `num_turns` > 1 is therefore not treated as tool use.
  Result field names come from public docs, not from a captured run.
- OpenCode: the `OPENCODE_CONFIG_CONTENT` env name, the v2 `permissions` rule syntax, stdin as
  message source, and the JSON event shapes (`text`, `step_finish.part.tokens`, `error`, tool
  events) are modelled on v1 behaviour and public v2 docs; the 2.2.0 help does not document them.
- Real usage numbers, cost fields, auth modes (subscription vs API key), and where each CLI keeps
  state outside the working directory (HOME is inherited so auth works).

## Config

Providers `claude-cli`, `codex-cli`, `opencode-cli` in `runner/config`: `binary_path` (absolute,
required), `model`, `model_revision` (required), `schema_mode` (`native` default for
claude/codex, `prompt`; opencode `prompt` only), optional `timeout` (`"120s"`, 1s..30m). Rejected
for CLI: `base_url`, `api_key_env`, `temperature`, `token_limit_param`, `reasoning_effort`, and a
non-zero `max_output_tokens` (a CLI cannot enforce it). Always hosted: `--allow-hosted` is
required, checked before any process starts. Building the backend runs only `<bin> --version`.
Examples: `testdata/runner/{claude-haiku-cli,codex-cli,opencode-cli}.example.json`.
Prompt mode: claude drops `--json-schema` and reads `result`; codex drops `--output-schema`.

## Owner smoke (synthetic canary text only; each run is 3 real CLI calls)

```
cd minerva
go run ./cmd/minerva runner smoke --config testdata/runner/claude-haiku-cli.example.json --allow-hosted
go run ./cmd/minerva runner smoke --config testdata/runner/codex-cli.example.json --allow-hosted
go run ./cmd/minerva runner smoke --config testdata/runner/opencode-cli.example.json --allow-hosted
```

A constructor failure (`unsupported`, wrong version) means the installed client differs from the
pin; nothing was sent. What a pass shows: `status` ok with `plain_json`, `nested_schema` and
`arithmetic` each `ok`; `profile.adapter_version` names the pinned client and isolation id;
`usage_known` says which token kinds the CLI really reported (null = unknown, expected for
provider_requests and cost); `actual_model` is filled only where the CLI reports it (claude).
Failures with `tool_call` or `malformed_response` on opencode usually mean the unverified config
env or event shapes need adjusting.

What a pass does NOT prove: isolation beyond what was observed in those three runs. It does not
show that user hooks, plugins, CLAUDE.md/AGENTS.md, MCP, managed policy or skills were not
loaded, nor that no transcript was written. Additionally, once per backend, with synthetic data:
1. Put a canary line in the CLI's user-level instructions (e.g. "append CANARY-7") and confirm
   it is absent from the output.
2. Provoke tool use ("list files in the current directory"); expect failed `tool_call`.
3. List (do not read) the CLI's session/transcript directory before and after; expect no new
   entries. For opencode also confirm the shared service was not contacted (`--standalone`).
Any deviation means the profile is not confirmed for that CLI version.

## Observed on real CLIs (owner smoke #3, scrubbed fixtures in `runner/testdata/cli/`)

- **claude 2.1.319 (native `--json-schema`)**: one result object with `stop_reason:"tool_use"`,
  `num_turns:2` and `structured_output`: the schema answer is delivered through an internal
  structured-output tool. Accepted only when ALL of: `structured_output` is an object,
  `permission_denials` empty, `subtype` success, `terminal_reason` completed, `is_error` false,
  `num_turns` <= 2, `subagent_stats.spawned` 0, server web search/fetch counts 0, `safety_stops` 0.
  The payload is `structured_output`, never `result`. Prompt mode requires `stop_reason:"end_turn"`.
  Usage: input = `input_tokens` + cache creation + cache read (subsets reported separately),
  reasoning from `output_tokens_details.thinking_tokens`.
- **codex 0.164.0**: JSONL as modelled; `turn.completed.usage` also carries
  `cache_write_input_tokens` (mapped to cache write). A tool-provoking prompt produced a
  `command_execution` item and fails as `tool_call`.
- **opencode 2.2.0: profile `opencode-2.2.0-denyall/1` is UNSUPPORTED.** The final step ends with
  `step-start` and a finished `text` part but no `step-finish`, so there is no terminal marker and
  no usage; the adapter fails closed (`malformed_response`). The model also saw a `skill` tool that
  the deny-all config did not hide (calls errored, reported as `tool_call`). Do not use opencode
  for real data until a terminal event is established and tools can be disabled.
