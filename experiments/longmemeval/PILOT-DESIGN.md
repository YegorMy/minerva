# LongMemEval pilot harness: design checkpoint

Status: design plus Go types (`minerva/experiments/longmemeval/pilot`). No runtime, no model call, no file IO. Binding inputs: RFC-013 longmemeval-review (owner decisions M288 win), lme-dev-measurement, lme-dev-results-review (2026-11-09). Reuses without modification: `longmemeval` (importer, `lme-framing/1`, `lme-benchmark/1`, `SamplePlan`), `e1/extract` (Runner use, freezes), `e1/harness` (retrieval, packing), `e1/answerexec` (durable journal), `e1/artifact` (ledger, price table), `e1/evaluation` (blind patterns).

Owner decisions applied: LME budget $100 total in the single ledger `.hive-workspace/lme-budget/ledger.jsonl` ($3.343056125 already settled by cost-only dev); extraction with both gpt-6-luna high and gpt-6.1-terra high; answerer gpt-6-luna high; judge only Claude Haiku through the existing `claude-cli` Runner backend (subscription); no gpt-4o judge; results are "haiku-judged", never an official LongMemEval score.

## 1. Cells, keys, completeness

Five cells over the same pilot50 (44 answerable + 6 abstention, from the committed sample plan):

| Cell | Representation | Extractor profile |
|---|---|---|
| raw | canonical chunks, no extractor (as E1 arm C) | empty |
| A/Luna, B/Luna | admitted-record formats A and B | gpt-6-luna high |
| A/Terra, B/Terra | same formats | gpt-6.1-terra high |

Row key `CellKey = (case, representation, extractor_profile, replicate)`. `raw` must have an empty extractor profile (validated); `A`/`B` must name one. The main run is replicate r0 only (`MainReplicas = 1`); more replicates are a later, separately budgeted decision with their own manifest.

Exact completeness (`ExpectedKeys`, `CheckCompleteness`): r0 expects 5 x 50 = **250 answer rows and 250 judgment rows**. The expected set is derived from the manifest (cases x cells x replicates) before any model call and is checked twice, before judging (answers) and before scoring (judgments). Rules:

- a duplicate row, a foreign case, a wrong cell or an extra replicate refuses the whole input (error, nothing scored);
- an absent key is reported as `missing`; rows keep explicit states `ok | failed | unknown | unrun | budget_stopped | unparsed | missing`; `unknown` keeps its ledger reservation; presence (`all_present`) and success (`complete`) are separate flags;
- headline metrics are always defined: `correct / all-scheduled` (unparsed, failed, missing and every non-ok row count 0) and, separately, `correct / parsed`, with the counts of failed, unknown, unrun, budget_stopped, unparsed and missing beside them (`JudgeTally`). A hard question that failed is never replaced by an easier one. (Replaces the earlier "null while any row is not ok" rule.)

This avoids the official `evaluate_qa.py` weakness (it iterates the supplied hypotheses and skips unknown ids, so omitted hard questions raise accuracy).

## 2. LME request wrapper

The frozen E1 extract and answer prompts, schemas and input formats are not edited. A wrapper (`RequestWrapperID = "lme-request/1"`, future code, not written now) builds the frozen E1 request and prepends ONE block, delimited by `FramingBegin`/`FramingEnd`, carrying the exact `longmemeval.FramingText`, to `Request.Input`. `Request.Instructions` and the frozen prompt files are untouched, so their hashes remain valid; the same block and delimiter bytes are used for both models and both stages (closes the old delivery question).

Extractor request: framing block + the unchanged A/B input. Session time already travels as `Part.Time` (the session RFC 3339 string); roles and turn ordinals are in the export parts. The wrapper must not add per-turn times. **No `question_date` and no question in extraction**: `ExtractIdentity` has no such field (tested by reflection).

Answerer request: framing block + the `question_date` as "now" (original string `YYYY/MM/DD (Dow) HH:MM` plus the normalized floating form) + the packed memory payload. Question date enters only here and in retrieval.

Raw cell: the same framing block and the same date/role/ordinal semantics. Every candidate unit of every cell (raw and A/B) is serialized with a header BEFORE selection (section 3): source dates and roles from its source tuples, plus citation metadata. A derived A/B unit with several sources keeps all of them as `SourceTuple`s in deterministic order; these are source dates, never the date of the described fact and never a `valid_from`.

Identity: `ExtractIdentity.Hash` and `AnswerIdentity.Hash` hash `(stage, wrapper id, framing id + sha256, base E1 request sha, profile id, profile settings sha256, final Runner request fingerprint, prompt sha, schema sha, [payload sha, question_date, cell])`. Names alone are not identity: the profile/settings sha256 and the final Runner fingerprint (effective profile, settings, limits) bind the actual bytes; the same holds for the embedding, reranker and projection pins in `AnswerSettings` (config sha256, not only ids). The framing hash is part of request and run identity, so (a) a changed framing text changes every request id, (b) the cost-only dev records (unframed) and any cache from them are structurally not reusable; they stay immutable evidence for cost only. Private labels, gold, `has_answer`, `_abs`, original ids and answer_session_ids never enter any request.

## 3. Shared answerer, retrieval and packing settings

Pinned in the manifest (`AnswerSettings`, validated against constants) before any pilot run and identical for all five cells:

- retrieval: BGE embedding + dense exact cosine top-k **50**, ties by stable id, one rerank call over the 50 (BGE reranker, `MaxPairs 50`), no lexical route, no query rewrite, scope = the case's whole context list;
- selection (`e1-score-pack-headers/1`): each candidate unit is first serialized as its final LME unit (date/role/source header, citation metadata, separators; exact bytes pinned by `UnitRenderSHA`), then the E1 algorithm runs on those serialized units: rerank score order, whole units, skip an oversized unit and continue, total memory payload cap **8192 UTF-8 bytes** (bytes, not tokens, headers included). This keeps the E1 algorithm but not E1's byte-identical selected set, because headers use cap; it is identical for raw and A/B;
- ordering (`chronological/1`, the only presentation rule, no fallback): after selection the chosen units are only permuted into ascending order of their anchor, the minimum source tuple `(session time, session ordinal, turn ordinal)` (`OrderAnchor`), then stable unit id (`UnitLess`); refs are unchanged and all source tuples stay in the header. Same for all cells, so it cannot favour a representation; it hashes into `PayloadSHA256`;
- answerer: gpt-6-luna high, frozen E1 answer instructions and schema (hashes pinned), attempts 3, timeout 300 s, backoff as frozen, same ledger.

Pilot versus dev separation: after the manifest hash is written nothing above (prompts, parser, top-k, cap, ordering, judge prompts) changes in response to pilot quality. Prompt or settings changes are allowed only while the 3 dev cases are the sole data seen, and invalidate the dev check. If a bug forces a change after pilot answers exist, the old pilot is declared void in a new manifest version and rerun at its own cost; pilot50 is not a tuning set.

## 4. Judge

**Haiku only**, via the existing `claude-cli` Runner backend; profile (model, effort/flags, settings bytes) pinned by hash as `RoleJudge`; no USD cost is invented for the subscription (`PriceKey` empty); call counts and latency are recorded instead, optionally capped per stage.

- Prompts: five texts ported in semantics from official `evaluate_qa.py` `get_anscheck_prompt` (read as reference; not downloaded, not executed). Mapping `JudgePromptID(type, abstention)`: single-session-user/assistant and multi-session -> `qa-default`; temporal-reasoning -> `qa-temporal` (off-by-one in days/weeks/months tolerated); knowledge-update -> `qa-update` (updated answer counts even with old info); single-session-preference -> `qa-preference` (rubric); any `_abs` -> `qa-abstention` (correct iff the answer states the information is unavailable). Their concatenated bytes hash is `PromptSetSHA256`.
- Typed gold: `FormatGold` (rule `lme-gold-format/1`): JSON string verbatim, JSON number as its original literal text (no float round trip), anything else (null, bool, array, object, empty string, trailing garbage such as `3]` or `"x"}`) is an error before any call. Original JSON type stays in the private map.
- Output: Haiku answers a short yes/no; `ParseVerdict` (`lme-judge-parse/1`) is strict: first token `yes` or `no` (case, edge punctuation ignored), otherwise unparsable. Up to `JudgeMaxAttempts = 3` TOTAL protocol attempts per task (not 1 + 3); only an unparsable response is retried, a parsed `no` (or `yes`) never is. After the last attempt the row is state `unparsed`: present, 0 in `correct/all-scheduled`, never relabelled "no". The call cap (`MaxCalls`) has priority over attempts.
- Retention: `JudgeRecord` stores the blind id, prompt id, attempts, earlier unparsable responses and the verbatim final response; the verdict is derived and validated against `ParseVerdict(raw)`, so a score can always be recomputed (`Yes` with raw `No`, arbitrary verdicts and missing ids are refused). Judge settings sit in the manifest.
- Blinding: the judge request (`JudgeRequest`) has only `blind_id`, `prompt_id`, question, gold, hypothesis: no case id, cell, representation, extractor, replicate or model name (tested). `blind_id` is an HMAC with a private seed, as in `evaluation/blind.go`; the owner map blind->key stays evaluator-private. The prompt id necessarily reveals the question kind (abstention vs other) and nothing more.
- Abstention: `_abs` comes only from the private map (never from the case id, never from the model-visible side). Reported separately from the 44 answerable; "abstention semantic score" stays distinct from any boolean consistency check.
- Completeness wrapper: judgments are produced and scored only through `CheckCompleteness` over the exact 250-key set; hypotheses come from the accepted answer journal, one per key. Failed/unknown/unparsed judgments stay visible.
- Labelling: every output carries `haiku-judged` (`JudgeSpec.Label`, `OfficialScore=false` validated). No gpt-4o numbers, no comparison to published tables except as a clearly flagged reference.

## 5. Manifest `lme-pilot/1`

Typed as `pilot.Manifest`, written and hashed once before the first pilot model call:

- inputs: `lme-benchmark/1` manifest pin, private sample-plan pin, `pilot_sha256`, the 50 opaque case ids, replicates;
- wrapper id and framing id/sha256 (equal to `longmemeval.FramingSHA256()`);
- cells (5) each with its own `extract.Freeze` pin (none for raw); model profiles (extractors x2, answerer, judge) with profile hashes and price keys; frozen A/B prompt+schema bundle pin; `AnswerSettings`; `JudgeSpec` (prompt set, parser id, gold-format id, concurrency, attempts);
- profile coupling (validated): unique profile ids with non-empty model, backend and settings sha256; extractors exactly {gpt-6-luna high, gpt-6.1-terra high} (metered); answerer gpt-6-luna high; judge a Haiku model on `claude-cli` with no price key; lanes are exactly the two extractors that the cells use;
- budget: price table pin, ledger path and its sha256 at freeze, cumulative `LedgerCeiling` **100 USD** (`NanoUSD`, nano-dollar integers so `3.343056125` is exact; overflow-safe check), `SpentBefore` = actual ledger total at freeze (cost-only dev plus the executed dev check, so the dev cap is not counted again), mandatory unique stage caps covering `extract:<profile>` for each lane and `answer`, `StopOnExceeded`. Preliminary incremental caps (until the dev recalculation; never auto-redistributed): dev check $3 (a stage cap, not a ledger ceiling of 3), extraction $65 = Terra $58 + Luna $7, answering $10. Haiku has no USD cap: `JudgeSpec` limits it to 250 tasks, 3 attempts and at most 300 calls including retries (dev: 5 tasks, 15 calls);
- policy: extraction concurrency per lane (dev used c=4), retry (3 attempts, 300 s, frozen backoff);
- run order: raw first (no extraction, cheap, also exercises retrieval and the judge path), then two parallel lanes, one per extractor model, each running **A then B**; each representation is answered as soon as its extraction completes;
- build: binary sha256 and clean VCS revision (model-bearing commands verify both, as in E1).

Budget stop. Each stage reserves before dispatch from the one ledger. When a stage cap or the ceiling would be exceeded, it stops dispatching, lets in-flight calls settle, and writes a `BudgetStop{stage, spent, unexecuted keys}`; those rows get state `budget_stopped` and stay in the report. Resume is allowed within the same manifest; no replacement questions, no ledger edits, no release of old reservations. The target is the whole pilot50. If a framed dev result later forces a common subset, its ids and one identical schedule for the compared cells are fixed before any pilot answer; a post-hoc intersection is diagnostic only, not the main unbiased comparison.

Cost outlook (to be refreshed by section 6): dev linear extrapolation for pilot50 extraction without framing is about $56.24 over four cells (Terra A 27.60, Terra B 22.67, Luna A 3.30, Luna B 2.66), total with spent about $59.58, remainder about $40.42 for framing overhead, answering (250 calls) and retries. Wall time about 5.8 h critical path for extraction (A then B per lane). These are forecasts, not guarantees.

## 6. Pre-pilot framed dev check

`DevCheckPlan` / `DevCheckMeasurement` pin exactly one dev case, `case_2ddeb307dfe4a2ae9beda9c3357ca7be` (58 segments). Unframed dev records may not be reused, so framed A/B answering is only possible for a case that is framed-extracted; one case through all five cells is therefore the end-to-end test: 58 x 4 = **232 framed extraction tasks** (about $1.1), **5 answers** (one per cell incl. raw) and **5 judge tasks** (at most 15 calls with retries). Incremental stage cap $3. Each measurement is keyed by (cell key, stage, segment, attempt) so retries and the many requests of one cell stay distinct. Outputs: tokens, cost, latency, protocol failures, framed vs unframed ratio per cell, updated forecast and stage caps. Hard rules: protocol/cost/latency only, no look at verdicts or answer quality, no unframed records. The plan refuses duplicate cases/extractors and any other case. Any prompt or wrapper fix is made, re-measured, and only then is the pilot manifest frozen with `SpentBefore` = actual ledger total.

## 7. Open questions

Resolved by review T0022.M310: selection by score then chronological presentation with headers inside the cap; one prepended Input block; one-case dev check; unparsed policy; whole pilot50 as target. Still open:

1. Exact `UnitRenderSHA` bytes of the serialized unit (header layout, separators, how many source tuples fit before a header is truncated: proposal, never truncate, a unit that does not fit is skipped like any oversized unit).
2. Preliminary caps ($3 dev, $58 + $7 extraction, $10 answering) are recalculated from the dev check; the reserve (about $20) is not redistributed automatically. Who approves a recalculated manifest?
3. Haiku subscription throughput for 250 tasks (latency/concurrency) is measured only on the 5 dev judge tasks.
4. If the budget forces a Terra subset of pilot50: ids and identical schedule fixed before answers; confirm that is preferred over dropping Terra B.
5. Turn-level hit via `has_answer` in the private map: evaluator-only diagnostic, not blocking the harness.

## 8. Runtime (package `pilotrun`, commands in `minerva-lme`)

Implemented without any live call in tests (fake runners). Highlights:

- Wrapper: `FrameBlock`/`WrapInput` prepend the identical framing block; extraction uses the opt-in hooks `extract.Options{InputWrap, WrapperID, StageCap, Gate}` (all zero = frozen E1 bytes, ids and resume checks) and `harness.ReadArmOptions.InputWrap`; `Ledger.ReserveStage` adds an atomic per-stage cap under the same flock as the ceiling. The wrapper id includes the framing sha, so run, task and request ids differ from any unframed run.
- Units: `RenderUnit` (`lme-unit/1`, header first, pinned by `UnitRenderSpec`/`UnitRenderSHA` and golden bytes); `SelectAndPack` = score order, whole units, headers inside the 8192-byte cap, then chronological order (anchor, unit id).
- Executor (`Exec`, `Journal`): durable JSONL journal with process lock, dangling attempt -> unknown, one atomic ledger reservation per attempt (metered: ceiling plus stage cap; Haiku: subscription call cap), shared per-model gate (`model_slots`, at most 8 per model across extraction, answering and retries), explicit stop records for the full remainder on a budget or call-cap stop; the expected 250 keys are never substituted.
- Judge: blinded request (HMAC blind id, no case/cell/model), prompts ported in semantics from `evaluate_qa.py`, strict parser, attempts and stop reasons per `JudgeRecord`, owner map blind->key only under `<run_root>/private/`.
- Dev check: stages `devcheck` (one atomic $3 metered cap across extraction and answering) and `devcheck-judge` (15 calls); `measurements.jsonl` only.

Commands: `minerva-lme pilot-manifest|pilot-validate|dev-check|pilot-run|pilot-report` (`minerva-lme pilot-run --help`).

### 8.1 Admission and durability (runtime review RT2)

- Admission (`validateRun`, before any model call): every profile's declared backend/model/effort/tariff is compared with the parsed settings and the actual backend; the ledger is the pinned LME ledger (canonical path) whose bytes still start with the sha-pinned historical prefix carrying exactly `SpentBefore` (appends are fine); every cell freeze is loaded and checked against the manifest (stage, ceiling, exact ledger file, profile, runner settings, tariff key, price table, attempt policy, timeout, r0-only replication).
- Loader (`LoadEnv`) pins the benchmark manifest, sample plan and partition, private map, price table, `questions.jsonl` (through the benchmark manifest), per-case sources and export manifest, the context ids by the public id scheme, the embedding/reranker settings and the real search-profile ids, and the prompt/schema/render/projection pins against the executable.
- The event locator is public (`PublicLocator`: sources + `longmemeval.EventID`); the private map feeds only gold/type/evidence for judge and reports.
- Retrieval resume reloads the record and proves it: payload hash and length, refs equal the payload's citations, identity recomputed from live unit renderings, question and pins, every packed unit a live rendering. The run root is bound to one manifest and mode (`RUN-<mode>.json`) and locked per launcher.
- Journal: strict replay; only an incomplete final line is repaired, a complete valid final record without newline is kept, any other corruption fails closed and leaves the file untouched. A durable `intent` precedes the ledger reservation; a ledger-only reservation (crash in between) is consumed as an explicit unknown attempt and never re-dispatched.
