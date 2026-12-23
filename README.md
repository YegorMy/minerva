# Minerva

**English** · [Русский](README.ru.md) &nbsp; | &nbsp; [Installation guide](install/INSTALL.md) · [Reference](docs/reference.md)

Minerva is a local memory for AI agents. It keeps your conversations with
Claude Code, Codex, ChatGPT and OpenCode in one store on your Mac. An agent
searches them over MCP and answers with a quote from the original message.

> **Beta.** We use Minerva every day, but on one Mac. Setup on a clean machine
> has had little testing, and commands may still change. Keep your original
> chat history and make [backups](docs/reference.md#import-your-opencode-and-claude-code-history).

## What it is for

You settled something two weeks ago in another chat. The new chat knows nothing
about it, and you explain it all again. With Minerva the agent can:

- **find it**, by meaning or by exact words, across all imported conversations;
- **check it**: open the original message and read what was said around it;
- **keep it**: save notes, tasks, and cards for people and events, with links
  to the messages they came from.

Search returns original messages, not summaries written by a model. We tried
summaries too: in our experiment the agent opened the right message in 5 of 80
attempts with topic cards and in 50 of 80 with a plain list of search results.
[The experiment notes](experiments/navigation/DESIGN.md) have the details.

## Install

You need a Mac with Apple Silicon, macOS 15 or later and [Homebrew](https://brew.sh).

```sh
brew install jq python@3.12
mkdir minerva && cd minerva
base=https://github.com/YegorMy/minerva/releases/download/v0.1.0-beta.1
curl -fLO "$base/minerva-darwin-arm64.tar.gz" -fLO "$base/SHA256SUMS"
shasum -a 256 -c SHA256SUMS
tar -xzf minerva-darwin-arm64.tar.gz
./minerva init --dry-run
./minerva init
```

`init --dry-run` only shows the plan and changes nothing.

The binary is not notarized by Apple. If you download it in a browser, macOS
will block it; the commands above avoid that. To build from source instead,
install Go 1.26 or later, clone the repository and use `go run ./cmd/minerva`
in place of `./minerva`.

`init` does the following:

1. installs [oMLX](https://github.com/jundot/omlx), a local model server, and
   downloads two models, about 1 GB each;
2. starts Minerva in the background and at every login;
3. runs a real search on a synthetic example;
4. connects Minerva to Claude Code and Codex, if you have them.

You can run it again: it completes what is missing and keeps your data. If a
step fails, the [installation guide](install/INSTALL.md) shows how to do it by hand.

### Add your history

A new memory is empty, and `init` doesn't read your history unless you ask. This
imports your Claude Code and Codex sessions, old ones included, and then checks
for new messages every minute:

```sh
./minerva init --import-history
```

If Minerva is already installed, stop it with
`launchctl bootout "gui/$(id -u)/org.minerva.standalone.owner"` and run the
command above: it reads all earlier sessions of both clients, whichever it finds.
If you gave `init` your own `--data`, `--prefix`, `--port` or `--label`, repeat
them here. Messages become searchable by meaning once they are indexed; a long
history takes a while.

For ChatGPT, [import the official export](docs/reference.md#import-a-chatgpt-export).

### Ask

Open a new Claude Code or Codex session and try:

> Find in Minerva what we decided about the retry limit, and show me the original message.

## How it works

1. **Import** copies the original records into SQLite. If a message changes
   later, the earlier version stays readable.
2. **Search** looks for matching words and for similar meaning, then a second
   model puts the best matches first. Both models run on your Mac.
3. **The agent** gets quotes with exact references and can open the
   conversation around any of them.

Notes and tasks belong to areas such as "work" or "home renovation", so an agent
can open one area and see what is going on there.

## Privacy

- Your data stays on your Mac, **unencrypted**. Turn on FileVault.
- Minerva calls only local models unless you pass `--allow-hosted`. It opens no
  network port.
- What the agent finds becomes part of its conversation, so **the quotes go to
  that agent's model provider**, such as Anthropic or OpenAI.
- A connected agent can read the whole memory. [`--areas`](docs/reference.md#connect-an-agent-to-a-running-owner)
  limits it to chosen areas, but this is not a sandbox: an agent with shell
  access can read the database directly.

## Limits

- `init` and the installer work only on Apple Silicon. CI builds and tests the
  code on Linux, but there is no Linux setup yet.
- `delete` removes a whole imported file, not a single message.

## Development

```sh
make fmt vet test
make race
make build
```

The first command checks formatting and runs static checks and tests.
`make race` runs the race detector and is slow. `make build` puts `minerva` and
`minerva-lab` into `out/`.

`minerva-lab` holds our experiments and benchmarks; the product does not depend
on it. See the [laboratory guide](experiments/README.md) and the
[engineering conventions](AGENTS.md). Found a bug? Open an issue, but leave
private conversations out of it.

## License

[MIT](LICENSE). Made by [Yegor](https://github.com/YegorMy) and [Aluna](https://github.com/aluna-prime).
