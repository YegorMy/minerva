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
- `--arm raw|facts|all|top` (default raw): `raw` gives the model only `search`, `around`, `timeline`; `facts` gives `recall` with
  gists (`record_kind=note`) filtered out (asks for 16, keeps 8); `all` is everything; `top` is `search` only within handles.
  Default raw + 20 tool calls is the owner's variant A (16.11); facts/all/top are kept as experimental arms. The arm is written to every record.
- `--arm tree`: the `raw` tools plus `list` / `open` over Minerva `node.list` / `node.open` (root = projects, then workspaces,
  sources, days; metadata only). The model sees nodes as `[hN узел]`, never raw refs. A source node works as `within` for
  search/timeline; `open` on a source/day node also returns quote handles (first/last record) for `around`. Unknown or
  non-node handles are tool errors, never a fallback to the root. Other arms do not get these tools.
- `--project-map FILE` (default `<workdir>/project-map.json` if present, else none): `owner-project-map/1` passed to
  `serve --stdio` and to CLI node calls. Without it nothing changes (every source is unassigned).
- Every line shows its date (`occurred_at`, else `valid_from`, else `дата неизвестна`; a gist shows the range of its
  quotes' dates, one extra `evidence` call) and `{record kind, author, source}` from fields Minerva returns.
  An undated record never breaks a call.
- Every tool call appends a `kind: tool_call` record to `log.jsonl` (qid, arm, tool, input, status ok|error|empty|unexpected,
  lines, record kinds, undated count, ms); the `qid` links it to the answer record. Private like the rest of the log.
- Caps: `--cap-usd` (session, 5), `--total-cap-usd` (ledger-wide, 30), `--max-tool-calls` (20).
- `--workdir` (default `<aluna>/.hive-workspace/owner-bench`) holds `log.jsonl`, `ledger.jsonl`, `store/`, `embedding.json`.
  It is refused if it resolves inside `minerva/`. Defaults: `--store <workdir>/store`, `--embedding-config <workdir>/embedding.json`
  if present, `--minerva minerva/bin/minerva-aa27b53` if present else `minerva`, replay `--log <workdir>/log.jsonl`.
- `log.jsonl` is private (questions, answers, ratings); `*.jsonl` is gitignored here as a safety net.
- Tests (fakes only, no network): `python3 -I -m unittest discover -s . -p 'test_bench*.py'` from this directory.

## Nugget measurement (arms comparison)

You write the questions file by hand, before you see any answer. Plain text, one block per question:

    # fake-1
    Where does the fictional owner keep the zebra? (the question may span several lines)
    - zebra is kept in the garage
    - it has been there since 2020

    # fake-2
    What colour is the fictional kettle?
    - red

`# id` starts a block (ids unique), the lines up to the first `- ` are the question, each `- ` line is one nugget
(a statement a correct answer must contain). Text before the first `# ` is ignored.

    bench nuggets-run --questions FILE --arms raw,facts,all --repeat 2 --aa raw --label X --model claude-sonnet-5-5
    bench nuggets-judge --label X [--model claude-haiku-5-5]
    bench nuggets-report --label X
    bench nuggets-blind --label X --n 10

- `nuggets-run`: answers every question in every arm `--repeat` times, plus the same number of extra `--aa` answers
  (arm key `raw-aa`, the noise set). Non-interactive; it takes the usual `--transport/--store/--cap-usd/--total-cap-usd/--ledger`
  and books to the same ledger (stage `nuggets-answer`). Rerun the same command to resume: a (question, arm key, rep)
  already in `log.jsonl` is skipped; a cap stop leaves a clean partial state.
- `nuggets-judge`: one Haiku call per answer: `{"covered": [bool per nugget], "unsupported_claims": N}` (unsupported = specific
  factual claims without a cited handle `[hN]` or contradicting a nugget). Booked with stage `nuggets-judge`; resumable (only
  unparsed answers are retried).
- `nuggets-report`: per arm key mean coverage and unsupported claims; A/A difference; then `all vs raw` and `facts vs raw`:
  per question the mean coverage over reps, ties dropped, questions taken in file order and the sequential rule applied:
  "лучше" at 5-0, 7-1 or 9-2; "не лучше" at 3 losses with 0-1 wins or 4 losses with 2-3 wins; otherwise "не решено".
  It also says whether the arm difference exceeds the A/A difference. Output is numbers and question ids only.
- `nuggets-blind`: shows you `--n` random (all, raw) answer pairs, arms hidden and in random order, logs your pick
  (`kind: nug_blind`) and prints how often it agrees with the judge. Already rated questions are skipped.

`nuggets-run` writes one `nug_plan` record per label (questions, arm keys, repeat) before the first paid call; rerunning with
a different plan under the same label is refused. The report takes the expected units from that plan, so an answer or
judgment that is missing (for example after a lost runtime) gives "не решено (неполные данные: N единиц без оценки)" instead of a verdict.
A log without a plan gets the verdict marked "(предварительно: нет плана прогона)".
