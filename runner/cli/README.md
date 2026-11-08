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
includes cache read and cache creation tokens.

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

## Owner smoke (after config wiring lands; synthetic input only)

Run once per backend with a canary setup, then compare against the report:
1. Put a canary instruction in the CLI's user-level instructions/hook (e.g. "always append
   CANARY-7") and confirm it does not appear in the output.
2. `minerva runner smoke --provider <cli provider>` with a trivial schema: expect status ok, a
   payload, `adapter_version` with the pinned client and isolation id.
3. Ask for something that needs a tool ("list files in the current directory"): expect failed
   `tool_call`, never ok.
4. Check no new session/transcript was written (claude: `~/.claude/projects`, codex:
   `~/.codex/sessions`, opencode: its data dir) - by listing, not reading, content.
5. Confirm usage tokens are non-null and the cost stays unknown; for opencode confirm no shared
   server was contacted (`--standalone`).
Any deviation means the profile is not confirmed for that CLI version.
