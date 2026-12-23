# Standalone Minerva on an Apple Silicon Mac

## Quick start: `minerva init`

A ready-made macOS arm64 build is attached to each GitHub release; the commands below run from source.

From the checked-out `minerva/` module on macOS 15+ with Apple Silicon, with Go 1.26+, `jq` (`brew install go jq`) and, for a fresh machine, `python3.12` (`brew install python@3.12`):

```sh
go run ./cmd/minerva init --dry-run
go run ./cmd/minerva init
```

The first command only prints the plan: no checks, network, files or services. The second one does the work: steps go to stderr, a short JSON summary to stdout.

`init` reuses an oMLX 0.7.2 already serving both pinned models on `127.0.0.1:8000`. Otherwise it installs oMLX into `~/.local/share/minerva-tools/venv`, downloads the two models at the pinned revisions into `~/.omlx/models` (resuming incomplete directories), and runs oMLX as the LaunchAgent `org.minerva.standalone.omlx`. It then installs the owner from a copy of the running binary through `install/install.sh`, and registers `minerva` in the installed Claude Code (`--scope user`) and Codex. Pass `--port`, `--prefix`, `--label`, `--space`, `--model-dir` as in the manual steps; `--data` goes before `init`. No history is read unless you pass `--import-history`, and no hooks or agent instructions are enabled.

**History.** `init --import-history` imports all main sessions of Claude Code (`$CLAUDE_CONFIG_DIR/projects`, else `~/.claude/projects`) and Codex (`$CODEX_HOME/sessions`, else `~/.codex/sessions`), including earlier ones, into the `--space` with origin `local`, and the owner keeps polling them. It takes the directories that exist and stops before any change if neither does. An existing owner job keeps its arguments and gets only the missing ones. To add history to an installed Minerva, stop your own owner (`launchctl bootout gui/$(id -u)/org.minerva.standalone.owner`) and repeat the command with the flag.

Only software (PyPI, GitHub) and the two model files (Hugging Face, about 1 GB each) are downloaded. Inference and every query stay on this Mac.

**Existing data.** An existing CLI store (`~/.local/share/minerva/minerva.db`) is used as it is; if both it and `PREFIX/store` exist the command stops and asks for `--data`. Always keep the same `--data` as the store you already use: another directory is an empty memory. If no owner is running for that store and it has no polling, `init` builds missing indexes with `evidence build --incremental` for `--space` before starting the owner. An existing owner job keeps its space: without `--space` that space is used, and a different `--space` is refused.

**Check.** The demo runs the real path (embedding, index, rerank) on a throwaway synthetic database, never your store and never written to memory. Then both profiles are checked on the running owner and your space is searched without printing results. "Checked on your memory" is reported only when that search returned hits with a working reranker. A space without any index is reported as such: on an empty store the demo check stands alone (`no search index yet`), a polling owner is waited for until its first publication, and for an unreadable store held by a running owner you get the command to stop your own owner and repeat with the same `--data`. Real failures are not masked. `reranker_unconfigured` means the owner was started without the reranker (`--rerank-config`); a missing index is a different cause (`candidate_route_unavailable` with both routes `no_generation`).

**Repeat.** Running it again completes what is missing: a running owner keeps its process, and its existing arguments (import roots, space, origin) are kept. A client that is not installed is named in the summary; repeat after installing it. A `minerva` entry is "already registered" only when its command and all arguments match exactly; anything else is reported with the `mcp remove` to run and never replaced. If another owner already serves the store, or the running owner uses other settings or binary, stop your own service (`launchctl bootout gui/$(id -u)/org.minerva.standalone.owner`) and repeat with the same `--data`, or restart it with this installation's `--embedding-config` and `--rerank-config`; never boot out a label you do not own. A server you run yourself on the port is never touched; if it lacks a model the message says what to add. Output of `hf`, `pip` and `launchctl` is not shown; a failure names its stage, and the steps in this guide reproduce it by hand.

**Separate services.** `init` is the same as the two parts below in order: oMLX (venv, models, `org.minerva.standalone.omlx`) and the owner (`install/install.sh`, label `org.minerva.standalone.owner`). Run either part alone with the manual steps; an oMLX you start yourself on the port is reused. To remove the services: `launchctl bootout gui/$(id -u)/org.minerva.standalone.owner` and `…/org.minerva.standalone.omlx`, delete the two plists in `~/Library/LaunchAgents`, and see the end of this guide for the clients.

The sections below are the manual path that `init` automates.

Use this guide from the checked-out `minerva/` module in a logged-in macOS user account. It installs one private store and a login service (the *owner*). Claude Code and Codex connect to that same store. The models run on the Mac. The only downloads are software and model files.

## Prepare the machine and models

1. Check `uname -sm` for `Darwin arm64` and `sw_vers -productVersion` for macOS 15 or later. Install the Apple command-line tools (`xcode-select --install` if needed), Go 1.26 or newer, and jq. Check `go version`, `/usr/bin/python3 --version` and `jq --version`. Homebrew users can install Go and jq with `brew install go jq`.
2. Install the **0.7.2** release of oMLX. Minerva's reranker and embedding profiles were audited against this release. The macOS app can serve the models across logins. For a terminal-only setup the commands below install the tagged source into a dedicated Python 3.12 environment (`brew install python@3.12` provides that interpreter). [oMLX 0.7.2 release](https://github.com/jundot/omlx/releases/tag/v0.7.2) · [Upstream setup](https://github.com/jundot/omlx/blob/v0.7.2/README.md#install)

   ```sh
   tools_dir="$HOME/.local/share/minerva-tools"
   python3.12 -m venv "$tools_dir/venv"
   "$tools_dir/venv/bin/python" -m pip install 'omlx @ git+https://github.com/jundot/omlx.git@v0.7.2' huggingface_hub
   ```

3. Download these exact revisions into the directory oMLX scans. Use `hf` from the environment above, or an existing Hugging Face CLI if using the app. The second repository is the audited MLX conversion of BAAI/bge-reranker-v2-m3. The leaf directory names below are the model IDs served to Minerva. [Embedding checkpoint](https://huggingface.co/mlx-community/bge-m3-mlx-fp16/tree/a37eddded9a6a1273a87fb8b0da0d1cdbd98aeec) · [Reranker checkpoint](https://huggingface.co/flaglow/BAAI-bge-reranker-v2-m3-mlx-fp16/tree/a8ecc6ca754ba536838a57583dc09c63f287b049)

   ```sh
   models="$HOME/.omlx/models"
   mkdir -p "$models"
   hf="${tools_dir:-$HOME/.local/share/minerva-tools}/venv/bin/hf"  # or hf=hf for the app
   "$hf" download mlx-community/bge-m3-mlx-fp16 --revision a37eddded9a6a1273a87fb8b0da0d1cdbd98aeec --local-dir "$models/bge-m3-mlx-fp16"
   "$hf" download flaglow/BAAI-bge-reranker-v2-m3-mlx-fp16 --revision a8ecc6ca754ba536838a57583dc09c63f287b049 --local-dir "$models/BAAI-bge-reranker-v2-m3-mlx-fp16"
   ```

4. In the app select that model directory, bind to `127.0.0.1` on port `8000` and start the server. With the terminal setup, run the following in a separate terminal and keep it open. The installer checks the version via `/openapi.json` and both advertised IDs via `/v1/models`. These checks use a loopback server with local inference access.

   ```sh
   "$HOME/.local/share/minerva-tools/venv/bin/omlx" serve --model-dir "$HOME/.omlx/models" --host 127.0.0.1 --port 8000
   ```

## Install the owner

```sh
prefix="$HOME/.local/share/minerva"
data="$prefix/store"
./install/install.sh --dry-run --prefix "$prefix" --data "$data"
./install/install.sh --prefix "$prefix" --data "$data"
```

`install.sh` also accepts `--binary FILE` (install a copy of that executable instead of building) and repeatable `--owner-arg ARG` (append an argument to the owner command), which `init` uses. This builds `$prefix/bin/minerva`, creates the store directory, copies the pinned embedding and reranking settings with the local port, and installs `~/Library/LaunchAgents/org.minerva.standalone.owner.plist`. The installed `rerank.json` sets `candidates_per_route` to 20 candidates from each index; without the field the default of 50 applies. The service uses the Mac's IANA time zone, starts at login, and writes to `$prefix/owner.log`. Pass `--port NUMBER` for another oMLX loopback port. Repeating the same installation keeps an already running job. `--no-start` prepares files for a later launch. `--label org.minerva.standalone.demo` selects a separate service for a separate store and prefix.

A fresh installation starts empty. `init --import-history` (above) connects both clients at once. With `install.sh` itself, to continuously import a client's history, **select it explicitly** with `--import-claude`, `--import-codex`, or both on the install command. This reads all main sessions in that client's projects/sessions directory, including older conversations, into space `personal` with origin `local`. The client directory must exist. The owner polls every minute and checks the search indexes up to once every five minutes. Set `CLAUDE_CONFIG_DIR` or `CODEX_HOME` to select a different client root. With history import off, adding selected files and building indices are explicit operations while the store is idle. See [Quick start](../docs/reference.md#quick-start).

For a first demo with real search results, use the two bundled synthetic messages. Run from the module directory and keep these `prefix` and `data` values for the client commands below.

```sh
prefix="$HOME/.local/share/minerva-demo"
data="$prefix/store"
CLAUDE_CONFIG_DIR="$PWD/testdata/demo" ./install/install.sh --import-claude \
  --label org.minerva.standalone.demo --prefix "$prefix" --data "$data"
```

To change import flags, port, or binary later, boot out this installation's job, then repeat the full install command with your chosen flags. For the default label:

```sh
launchctl bootout "gui/$(id -u)/org.minerva.standalone.owner"
```

## Connect the clients

The installer prints commands with the paths you supplied. Use the command for each installed client. Run the Claude command once from any directory. Claude Code saves the registration in your user configuration (`~/.claude.json` by default), so the same store is available in all your projects. If you previously registered Minerva for a single project, its entry is in that project's `.mcp.json`.

```sh
claude mcp add --scope user --transport stdio minerva -- "$prefix/bin/minerva" --data "$data" mcp --stdio --space personal --agent claude
codex mcp add minerva -- "$prefix/bin/minerva" --data "$data" mcp --stdio --space personal --agent codex
```

Open a **new Codex thread** after registration. For a session-scoped lookup pass provider `codex`, origin `local` and the value of `CODEX_THREAD_ID` from that thread's shell. In Claude Code, open a new session in any project.

For Claude's compact hook, generate the entry below with your actual paths. Add it once to the `hooks.SessionStart` array in `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR/settings.json` if configured), keeping existing entries. On startup and after context compaction it asks the owner about the current Claude session. Full recovery of earlier messages requires importing that conversation with the same space and origin.

```sh
/usr/bin/python3 - "$prefix/bin/minerva" "$data" <<'PY'
import json, shlex, sys
cmd = shlex.join([sys.argv[1], "--data", sys.argv[2], "compact-hook", "--space", "personal", "--origin", "local"])
print(json.dumps({"matcher":"startup|compact", "hooks":[{"type":"command", "command":cmd}]}, indent=2))
PY
```

The installer prints a short memory workflow for agents. To append it once to both clients' global instruction files, pass `--write-instructions`. By default you can copy it into the selected project's instructions yourself. Outside a harness the agent calls the tools to retrieve relevant quotes.

## Verify the install

The installer waits for HTTP 204 from the owner's private `/ready` socket. In a new client session call `source_search` with `{"text":"project","limit":1}` to check the MCP connection and literal search. An empty store returns an empty result. After importing the bundled synthetic `testdata/demo` and publishing both indexes, call `search` with `{"query":"local project note"}`. Check for `coverage.rerank.status = ok` and open a hit's cited message with `source_around`. If the owner is ready but semantic search has missing coverage, inspect `$prefix/owner.log` for index publication and check the two model IDs served on the configured port.

To uninstall, boot out your chosen label and remove its plist. For Claude Code, run `claude mcp remove --scope user minerva` and remove the Minerva hook entry from your user settings if installed. For Codex, run `codex mcp remove minerva` if registered. Keep the store directory to retain your conversations and notes.
