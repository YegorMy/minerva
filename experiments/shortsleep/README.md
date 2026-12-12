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
    python3 shortsleep.py run --config ~/.config/aluna/short-sleep.toml --prepared <output_dir>/prepared-XXXXXXXXXX --max-usd 0.50 \
        --segments s001,s003 --max-output-tokens 16384       # subset, one larger output limit (see below)
    python3 shortsleep.py variant --config CONFIG --prepared <output_dir>/prepared-SOURCE --windows s006:23-26,s007:13-16 [--owner-only]
    python3 -I -m unittest discover -s . -p 'test*.py'       # synthetic only, no network

`prepare` (local, no key, no network) reads Minerva SQLite with `mode=ro` (+ `query_only`), takes only the listed main
conversations and finished London days, and writes under `output_dir/prepared-<digest>/`:
`plan.json` (segments, exactly what the provider would receive, plus local-number → event/revision map), `state.json`
(card state at each day boundary and its sources with revision numbers, for your local reconciliation, never sent),
`estimate.json` (segments = calls, chars, input-token and USD **reserves**, skipped counts). Reserves are local: UTF-8 bytes of
rule + prompt plus a fixed 200-token margin, priced at the highest tier. They are not billed amounts and not a guarantee.
Console shows counts only.

`run` requires all of: `short_sleep = true`; `max_usd > 0` in settings **and** `--max-usd` equal to it; the prepared set's
total USD reserve ≤ that limit (else nothing is sent); the prepared set made with the current settings (`model`,
`conversations`, `days`, `space`, `timezone`, `segment_chars`, `max_output_tokens`), else refused before any network call
and `prepare` must be run again; `MINERVA_ANTHROPIC_API_KEY` in the environment of that run (no other key is read).
One Messages call per segment, no tools, no retries (client `max_retries=0`); before each send spent + that call's reserve
must fit the limit; actual usage is booked via `cost_of`; a failed call books its reserve and stops the run.
Output `output_dir/run-*/`: `answers.jsonl` (raw model text), `proposals.json`, `report.json`, `ledger.json` (one row per
attempted segment with its final status and cost), all mode 0600.

### Subset run with a larger output limit

`--segments s001,s003 --max-output-tokens 16384` (both or neither) sends only the named segments, each once, in the
order of the prepared set, with the output limit given here. Use it to re-ask a few segments that were cut at the limit.
Before anything else `run` checks the prepared set exactly as above (digest, rule, all setting keys, including the
config's `max_output_tokens`, which must still match the prepared set). Then it selects the ids; an empty list, a
duplicate, an unknown id or a limit that is not positive is refused with nothing sent. Each chosen segment's reserve is
recalculated with the same local estimate at the new limit; the sum of those reserves must fit `--max-usd`, and the
budget is checked again before every call and booked at the reserve on failure. The prompt and rule are unchanged.
The prepared set is not rewritten. `report.json` adds `source_digest`, `selected_segments`, `max_output_tokens` and
`reserve_usd_total`; there are no automatic retries.

## Task-transition probe (`probe = "tasks"`, PRD §5.1)

Same stand, same commands, same limits, flag, usage booking and reserve protocol; set `probe = "tasks"` in the settings file (default
`cards`; the cards plan and digest are unchanged). Read-only, local prototypes only: nothing here writes or calls memory.
`prepare` takes the same chats, days and finished turns, keeps **every owner message and only Aluna's last reply** of a turn
(uncut), and splits a day where the conversation's area changes. The area is read from the already loaded system rows
(`area_select` / `window_start` with `raw.data.context_id`, an explicit empty `context_id` resets; as the harness `leftArea`);
unknown area → turn skipped and counted (`area_unknown`). For each fragment it builds the owner's open `commitment`/`plan` tasks of that one area
as they stood **before the fragment's first message**: latest revision (statement, assignee, due), latest transition
(`created`/`reopened`) and latest `kind=task` placement, each read separately by normalised `recorded_at`. No transition → `no_transition`,
no placement → `placement_unknown`: not sent, counted per segment (`tasks_included`, `tasks_skipped`). Standalone `bel_<32 lowercase hex>` and `pnote_<32 lowercase hex>` references inside a task's free text are shown as `[task]` and `[note]` (no lookup,
no other text changed; local ids are never sent). The list counts toward `segment_chars`;
a turn that does not fit with it is `oversize_with_memory` (never cut). Models see `T<n> | owner | status | due | text` and `m<N>` messages only.
`plan.json` keeps the local `T<n>` → task id / revision map, `parts` of owner messages, and the mode and schema hash; `run` refuses a set made for the other
probe, rule or schema. One Messages call per segment with `output_config={"format":{"type":"json_schema",...}}` (constant schema in
`task_probe.py`), no tools, no cache, no retries. The reserve includes the schema bytes.

Answers must be exactly the schema's JSON: cut (`truncated_output`), `refusal` (`refused`), not-JSON or fenced JSON (`parse_error`) are failures, never an empty list.
Each proposal is checked locally (shape, task number, owner message, quote exactly inside ONE text part): reasons are counted in `error_counts`.
Two proposals on one task are both `same_task_conflict`. A valid one gets a `prototype` in `proposals.json`: the arguments
`memory_note` would take (`complete`/`cancel` + `id`/`expected_revision`, or `create` + `context_id`/`statement`/`record_kind=commitment`/`assignee=owner`)
with `transition_source` `ref` + `quote` + UTF-8 byte `span`; no `session_id`/`request_id`, never called. Comparing with real transitions is manual.

## Comparison input: `variant` (tasks probe only)

Compare one model or rule on different slices, or several models on the same input, without touching the source plan:

    python3 shortsleep.py variant --config cmp.toml --prepared <output_dir>/prepared-SOURCE --windows s006:23-26,s007:13-16,s008
    python3 shortsleep.py run --config cmp.toml --prepared <output_dir>/prepared-NEW --max-usd 0.50

`variant` is local (no key, no network, no database, works with `short_sleep = false`). The source must be an unmodified tasks plan
(digest, schema hash, and `space`, `timezone`, `conversations`, `days`, `segment_chars`, `max_output_tokens` equal to `--config`). `model`
and the rule come from `--config`: `model` is `claude-haiku-5-5`, `claude-sonnet-5-5` or `gpt-6-luna` (cards: Haiku only), and optional
`task_rule_file = "/abs/rule.txt"` is the exact UTF-8 system rule (else the built-in one; it also applies to plain `prepare`).
`--windows`: `sID` is a whole segment, `sID:A-B` the messages m**A** to m**B** (1-based, inclusive) of that source segment; they must start and end
on whole turns; windows must not repeat or overlap; any list problem is refused. Each window becomes a segment `v001`, `v002`… (in the order
given) that records its source id and window. The task block before the dialogue is copied byte for byte from the source segment (it is the
state before the original fragment, not recomputed); m numbers and `T` numbers stay as in the source. A whole segment gives the identical prompt.
`--owner-only` drops Aluna's replies (original numbering kept) for a diagnostic "already recorded" comparison.
The new `prepared-<digest>/plan.json` binds the source digest, windows, owner-only flag, model, rule and schema hashes; `estimate.json` and the
console show the recomputed reserve before anything is sent. Then the ordinary `run` (same config) applies the same checks, limit, one call per segment,
no retry; `report.json` adds `variant`. `gpt-6-luna` is refused if a prompt reserve is above 272000 tokens.

`gpt-6-luna` runs through the OpenAI Responses API (`POST /v1/responses`, one attempt, 600 s timeout, `store=false`, `reasoning.effort=medium`,
explicit prompt-cache mode without breakpoints, strict JSON schema) with `OPENAI_API_KEY` read only by a real `run`. Cached and cache-write
tokens are taken as parts of `input_tokens`. A refusal, `max_output_tokens` cut or an unfinished response is a failure; a transport error books the reserve and stops.

## What is selected and what is not

- Source: events of the explicitly listed main conversations: provider `aluna`, `external_id` = `aluna:session:<id>`, in the chosen
  space (default `owner`). Side conversations (non-empty `parent_id`) are refused and counted. Only owner, aluna, system and agent rows are read;
  tool and memory rows are filtered in SQL and never read. Text is `event_revisions.body` parts; `turn_id`, role, kind and `partial` come
  from the stored journal line (`raw`). `lexical_text`/FTS is never read.
- A deleted event has lost its revision rows, so its turn boundary cannot be restored: the whole conversation is refused as
  `conversation_deleted_event`, never sent as a fragment.
- An owner turn starts with the owner's message, has no `wake` or `engine_turn` row, and qualifies only if it ends with `turn_completed`,
  has Aluna's reply and visible text, and has no partial, agent or revised rows. Any turn the owner did not start (wake, engine turn) is
  `autonomous_turn`: counted apart, never sent. Other rejected turns are counted by reason (`estimate.json` → `skipped`).
  A turn longer than `segment_chars` is reported as `oversize_turn`, never cut.
- Skip counts cover only the chosen days. A turn's day is the London date of its end; an unfinished turn takes the day of its last visible row.
  `turns_per_day` counts only turns packed into segments.
- Segments are whole turns in journal order, one conversation at a time. Days must already be finished.
- Provider input: rule №5 text + messages as `<<mN | London time | owner|aluna>>`. No card text, ids, tools, memory or earlier answers.
- State at boundary: latest published `card_revisions` row per person/event card with `recorded_at` before the end of the day; no card history
  before the boundary → `known: false` (unknown, not "empty"). Cards later merged are marked `merged_later`.

## Results and checks

Each proposal (people/events only) must carry verbatim quotes tagged with a segment message number. The stand checks kind, schema,
that the message exists and that each quote is an exact substring of it; failures stay in `proposals.json` with `errors` and are counted in
`report.json` (`error_counts`). Proposals (person or event) backed only by Aluna's own words are flagged `only_aluna_quotes`: her words
do not confirm an event or a stable fact about a person, which needs the owner's words (the rule says so). Output cut at the token limit
(`truncated_output`), unparsable answers (`parse_error`) and failed calls are counted as segment statuses; an empty proposal list is normal.
Whether a proposal is right, and the independent marking of what should have been saved, is your manual work outside this tool.

## Limits

Not a service; one operator, one machine. Cards: Haiku 5.5 only. Costs are estimates from ownerbench tariffs (highest tier assumed for the reserve).
Verbatim check is exact (no whitespace normalisation). Boundary state uses `recorded_at` of card revisions, which is the best the schema offers;
merges and evidence verification after the boundary are not reconstructed. Tests cover synthetic data only; the first live dry run is the
`prepare` command above on your own settings file.
