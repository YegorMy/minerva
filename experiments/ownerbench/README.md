# ownerbench

Claude answers one question at a time from a Minerva store through tools; you rate the answer.
Key: only `MINERVA_ANTHROPIC_API_KEY` is read (set it in your shell). Python deps: `requirements.txt`.

Run via the wrapper (not tracked, lives next to the private data):

    .hive-workspace/owner-bench/bench ask --label X [--model claude-haiku-5-5]
    .hive-workspace/owner-bench/bench batch --from-labels A,S --label B --model claude-opus-5-5
    .hive-workspace/owner-bench/bench replay --label S --model claude-sonnet-5-5

- `ask`: type a question, read answer + citations + timing, rate `1 / 2 / 3 [note]`; empty line exits.
- `batch`: silently answers all unique ask-questions of the given labels, then you rate them one by one.
- `replay`: re-asks the label-A questions on another store/model, then blind A/B comparison.
- `--transport stdio --minerva /path/to/new/minerva`: one `minerva serve --stdio` process for the whole
  ask/batch/replay command. Readiness is checked before the first model call. Handles still restart for each
  question. The session holds a shared store lock: exit the bench before importing, applying, building indexes
  or deleting. The store must be checkpointed with no pending deletion recovery. EOF or cancellation closes
  the session. A lost response interrupts the current question and records `kind: tool_error` in the log;
  the next question starts a new runtime before any paid turn. The interrupted call/question is never retried.
  Client timeout is 330s, allowing the server's default 300s deadline to return its error.
  `--transport cli` retains the previous
  per-tool process path for A/B and is the default for compatibility with the old pinned binary.
- `--arm raw|facts|all` (default all): `raw` gives the model only `search` + `open_span`; `facts` gives `recall` with
  gists (`record_kind=note`) filtered out (asks for 16, keeps 8); `all` is everything. The arm is written to every record.
- Every line shows its date (`occurred_at`, else `valid_from`, else `дата неизвестна`; a gist shows the range of its
  quotes' dates, one extra `evidence` call) and `{record kind, author, source}` from fields Minerva returns.
  An undated record never breaks a call.
- Every tool call appends a `kind: tool_call` record to `log.jsonl` (qid, arm, tool, input, status ok|error|empty|unexpected,
  lines, record kinds, undated count, ms); the `qid` links it to the answer record. Private like the rest of the log.
- Caps: `--cap-usd` (session, 5), `--total-cap-usd` (ledger-wide, 30), `--max-tool-calls` (10).
- `--workdir` (default `<aluna>/.hive-workspace/owner-bench`) holds `log.jsonl`, `ledger.jsonl`, `store/`, `embedding.json`.
  It is refused if it resolves inside `minerva/`. Defaults: `--store <workdir>/store`, `--embedding-config <workdir>/embedding.json`
  if present, `--minerva minerva/bin/minerva-aa27b53` if present else `minerva`, replay `--log <workdir>/log.jsonl`.
- `log.jsonl` is private (questions, answers, ratings); `*.jsonl` is gitignored here as a safety net.
- Tests (fakes only, no network): `python3 -I -m unittest discover -s . -p 'test_bench*.py'` from this directory.
