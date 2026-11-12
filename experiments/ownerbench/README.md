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
- Caps: `--cap-usd` (session, 5), `--total-cap-usd` (ledger-wide, 30), `--max-tool-calls` (10).
- `--workdir` (default `<aluna>/.hive-workspace/owner-bench`) holds `log.jsonl`, `ledger.jsonl`, `store/`, `embedding.json`.
  It is refused if it resolves inside `minerva/`. Defaults: `--store <workdir>/store`, `--embedding-config <workdir>/embedding.json`
  if present, `--minerva minerva/bin/minerva-aa27b53` if present else `minerva`, replay `--log <workdir>/log.jsonl`.
- `log.jsonl` is private (questions, answers, ratings); `*.jsonl` is gitignored here as a safety net.
- Tests (fakes only, no network): `python -m unittest test_bench.py` from this directory.
