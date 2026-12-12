# shortsleep — experimental stand, not a product

Question (PRD-minerva-short-sleep §§1–4): does a cheap model, re-reading finished days of Aluna's main conversations,
find person/event card changes that the live memory rule missed? This stand only **proposes**; it never writes memory,
runs nothing in the background and opens nothing but the files you name. Python 3.11+; `run` needs `anthropic==2.8.0`
(`requirements.txt`, imported only when a real call is about to happen). Tariffs and `cost_of` come from
`../ownerbench/bench.py`; all USD figures are **estimates**, not billed amounts.

## Settings (separate file, not the harness `config.toml`)

Copy [`short-sleep.example.toml`](short-sleep.example.toml) yourself, e.g. to `~/.config/aluna/short-sleep.toml`, and pass it
with `--config` (the tool never creates or looks for it). Unknown keys are refused.
`short_sleep = false` is the switch: with it off `prepare` still works, `run` exits before reading the key or touching the network.
Switch it off again by setting `short_sleep = false`, or simply do not run `run`: there is nothing else to disable.

## Commands (from `minerva/experiments/shortsleep`)

    python3 shortsleep.py prepare --config ~/.config/aluna/short-sleep.toml
    python3 shortsleep.py run --config ~/.config/aluna/short-sleep.toml --prepared <output_dir>/prepared-XXXXXXXXXX --max-usd 0.50
    python3 -I -m unittest discover -s . -p 'test_shortsleep.py'      # synthetic only, no network

`prepare` (local, no key, no network) reads Minerva SQLite with `mode=ro` (+ `query_only`), takes only the listed main
conversations and finished London days, and writes under `output_dir/prepared-<digest>/`:
`plan.json` (segments, exactly what the provider would receive, plus local-number → event/revision map), `state.json`
(card state at each day boundary and its sources with revision numbers, for your local reconciliation, never sent),
`estimate.json` (segments = calls, chars, input/output token upper bounds, USD upper bound, skipped counts).
Console shows counts only.

`run` requires all of: `short_sleep = true`; `max_usd > 0` in settings **and** `--max-usd` equal to it; the prepared set's
total USD upper estimate ≤ that limit (else nothing is sent); `MINERVA_ANTHROPIC_API_KEY` in the environment of that run
(no other key is read). One Messages call per segment, no tools, no retries (client `max_retries=0`); before each send
spent + that call's upper bound must fit the limit; actual usage is booked via `cost_of`; a failed call books its upper
bound and stops the run. Output `output_dir/run-*/`: `answers.jsonl` (raw model text), `proposals.json`, `report.json`, `ledger.json`, all mode 0600.

## What is selected and what is not

- Source: events of the explicitly listed main conversations (`external_id` = `aluna:session:<id>` or `<id>`) in the chosen space (default `owner`);
  side conversations (non-empty `parent_id`) are refused and counted. Text is `event_revisions.body` parts; `turn_id`, role, kind and `partial`
  come from the stored journal line (`raw`). `lexical_text`/FTS is never read.
- A turn qualifies only if it has `system/turn_completed`, no deleted/tombstoned event, no `partial` Aluna text, no side/agent row,
  only first revisions, and visible text. Interrupted, failed, unfinished, partial, deleted, revised and over-long turns are **counted by reason**
  (`estimate.json` → `skipped`); a turn longer than `segment_chars` is reported as `oversize_turn`, never cut.
- Day = London date of the turn's end. Segments are whole turns in journal order, one conversation at a time. Days must already be finished.
- Provider input: rule №5 text + messages as `<<mN | London time | owner|aluna>>`. No card text, ids, tools, memory or earlier answers.
- State at boundary: latest published `card_revisions` row per person/event card with `recorded_at` before the end of the day; no card history
  before the boundary → `known: false` (unknown, not "empty"). Cards later merged are marked `merged_later`.

## Results and checks

Each proposal (people/events only) must carry verbatim quotes tagged with a segment message number. The stand checks kind, schema,
that the message exists and that each quote is an exact substring of it; failures stay in `proposals.json` with `errors` and are counted in
`report.json` (`error_counts`). Proposals backed only by Aluna's own words are flagged `only_aluna_quotes`. Output cut at the token limit
(`truncated_output`), unparsable answers (`parse_error`) and failed calls are counted as segment statuses; an empty proposal list is normal.
Whether a proposal is right, and the independent marking of what should have been saved, is your manual work outside this tool.

## Limits

Not a service; one operator, one machine. Haiku 5.5 only. Costs are estimates from ownerbench tariffs (highest tier assumed for the upper bound).
Verbatim check is exact (no whitespace normalisation). Boundary state uses `recorded_at` of card revisions, which is the best the schema offers;
merges and evidence verification after the boundary are not reconstructed. Tests cover synthetic data only; the first live dry run is the
`prepare` command above on your own settings file.
