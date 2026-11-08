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
- an absent key is reported as `missing`; rows keep explicit states `ok | failed | unknown | unrun | budget_stopped | missing`; `unknown` keeps its ledger reservation;
- accuracy is reported as correct / all-scheduled with the state counts beside it; it is `null` while any row is not `ok` (E1 convention). A hard question that failed is never replaced by an easier one.

This avoids the official `evaluate_qa.py` weakness (it iterates the supplied hypotheses and skips unknown ids, so omitted hard questions raise accuracy).

## 2. LME request wrapper

The frozen E1 extract and answer prompts, schemas and input formats are not edited. A wrapper (`RequestWrapperID = "lme-request/1"`, future code, not written now) builds the request in two layers: the unchanged base E1 request, then one fixed, delimited block carrying the exact `longmemeval.FramingText` (floating wall-clock times, session-level timestamps with minute precision, turn ordinal order, relative dates relative to the session time, question date meaning). It is delivered as additional leading user-side context, not by editing a prompt file, so the frozen prompt hashes remain valid.

Extractor request: framing block + the unchanged A/B input. Session time already travels as `Part.Time` (the session RFC 3339 string); roles and turn ordinals are in the export parts. The wrapper must not add per-turn times. **No `question_date` and no question in extraction**: `ExtractIdentity` has no such field (tested by reflection).

Answerer request: framing block + the `question_date` as "now" (original string `YYYY/MM/DD (Dow) HH:MM` plus the normalized floating form) + the packed memory payload. Question date enters only here and in retrieval.

Raw cell: the same framing block and the same date/role/ordinal semantics. Raw units carry session date and role in the rendered unit header; A/B units carry the session date of their sources via provenance. So all five cells see one date/role semantics.

Identity: `ExtractIdentity.Hash` and `AnswerIdentity.Hash` hash `(stage, wrapper id, framing id + sha256, base E1 request sha, profile, prompt sha, schema sha, [payload sha, question_date, cell])`. The framing hash is part of request and run identity, so (a) a changed framing text changes every request id, (b) the cost-only dev records (unframed) and any cache from them are structurally not reusable; they stay immutable evidence for cost only. Private labels, gold, `has_answer`, `_abs`, original ids and answer_session_ids never enter any request.

## 3. Shared answerer, retrieval and packing settings

Pinned in the manifest (`AnswerSettings`, validated against constants) before any pilot run and identical for all five cells:

- retrieval: BGE embedding + dense exact cosine top-k **50**, ties by stable id, one rerank call over the 50 (BGE reranker, `MaxPairs 50`), no lexical route, no query rewrite, scope = the case's whole context list;
- packing: E1 rule (`e1-pack/1`): walk by rerank order, pack whole units with citation metadata, skip an oversized unit and keep considering the rest, memory payload cap **8192 UTF-8 bytes** (bytes, not tokens);
- ordering rule `chronological/1` (the only LME-specific rule): the set of units chosen by the E1 packer is not changed; for presentation only, the selected units are re-ordered by (session time, session ordinal, source turn ordinal, unit id) and each is preceded by its session date and, for raw, role. This is a rendering rule of the wrapper, it hashes into `PayloadSHA256`, and it is the same for all cells, so it cannot favour a representation. If E1 packing already requires score order for citation display, the wrapper keeps score order for the E1 payload and appends only the date header (open question 1);
- answerer: gpt-6-luna high, frozen E1 answer instructions and schema (hashes pinned), attempts 3, timeout 300 s, backoff as frozen, same ledger.

Pilot versus dev separation: after the manifest hash is written nothing above (prompts, parser, top-k, cap, ordering, judge prompts) changes in response to pilot quality. Prompt or settings changes are allowed only while the 3 dev cases are the sole data seen, and invalidate the dev check. If a bug forces a change after pilot answers exist, the old pilot is declared void in a new manifest version and rerun at its own cost; pilot50 is not a tuning set.

## 4. Judge

**Haiku only**, via the existing `claude-cli` Runner backend; profile (model, effort/flags, settings bytes) pinned by hash as `RoleJudge`; no USD cost is invented for the subscription (`PriceKey` empty); call counts and latency are recorded instead, optionally capped per stage.

- Prompts: five texts ported in semantics from official `evaluate_qa.py` `get_anscheck_prompt` (read as reference; not downloaded, not executed). Mapping `JudgePromptID(type, abstention)`: single-session-user/assistant and multi-session -> `qa-default`; temporal-reasoning -> `qa-temporal` (off-by-one in days/weeks/months tolerated); knowledge-update -> `qa-update` (updated answer counts even with old info); single-session-preference -> `qa-preference` (rubric); any `_abs` -> `qa-abstention` (correct iff the answer states the information is unavailable). Their concatenated bytes hash is `PromptSetSHA256`.
- Typed gold: `FormatGold` (rule `lme-gold-format/1`): JSON string verbatim, JSON number as its original literal text (no float round trip), anything else (null, bool, array, object, empty string) is an error before any call. Original JSON type stays in the private map.
- Output: Haiku answers a short yes/no; `ParseVerdict` (`lme-judge-parse/1`) is strict: first token `yes` or `no` (case, edge punctuation ignored), otherwise `unparsed`, which is a separate state, never "no". One retry for transport failure, none for unparsed.
- Retention: `JudgeRecord` stores the verbatim raw response, prompt id, blind id, state and verdict; judge settings sit in the manifest.
- Blinding: the judge request (`JudgeRequest`) has only `blind_id`, `prompt_id`, question, gold, hypothesis: no case id, cell, representation, extractor, replicate or model name (tested). `blind_id` is an HMAC with a private seed, as in `evaluation/blind.go`; the owner map blind->key stays evaluator-private. The prompt id necessarily reveals the question kind (abstention vs other) and nothing more.
- Abstention: `_abs` comes only from the private map (never from the case id, never from the model-visible side). Reported separately from the 44 answerable; "abstention semantic score" stays distinct from any boolean consistency check.
- Completeness wrapper: judgments are produced and scored only through `CheckCompleteness` over the exact 250-key set; hypotheses come from the accepted answer journal, one per key. Failed/unknown/unparsed judgments stay visible.
- Labelling: every output carries `haiku-judged` (`JudgeSpec.Label`, `OfficialScore=false` validated). No gpt-4o numbers, no comparison to published tables except as a clearly flagged reference.

## 5. Manifest `lme-pilot/1`

Typed as `pilot.Manifest`, written and hashed once before the first pilot model call:

- inputs: `lme-benchmark/1` manifest pin, private sample-plan pin, `pilot_sha256`, the 50 opaque case ids, replicates;
- wrapper id and framing id/sha256 (equal to `longmemeval.FramingSHA256()`);
- cells (5) each with its own `extract.Freeze` pin (none for raw); model profiles (extractors x2, answerer, judge) with profile hashes and price keys; frozen A/B prompt+schema bundle pin; `AnswerSettings`; `JudgeSpec` (prompt set, parser id, gold-format id, concurrency, attempts);
- budget: price table pin, ledger path and its sha256 at freeze, ceiling **100 USD** (`NanoUSD`, nano-dollar integers so `3.343056125` is exact), `SpentBefore`, per-stage caps, `StopOnExceeded`; validation requires caps + prior spend <= ceiling;
- policy: extraction concurrency per lane (dev used c=4), retry (3 attempts, 300 s, frozen backoff);
- run order: raw first (no extraction, cheap, also exercises retrieval and the judge path), then two parallel lanes, one per extractor model, each running **A then B**; each representation is answered as soon as its extraction completes;
- build: binary sha256 and clean VCS revision (model-bearing commands verify both, as in E1).

Budget stop. Each stage reserves before dispatch from the one ledger. When a stage cap or the ceiling would be exceeded, it stops dispatching, lets in-flight calls settle, and writes a `BudgetStop{stage, spent, unexecuted keys}`; those rows get state `budget_stopped` and stay in the report. Resume is allowed within the same manifest; no replacement questions, no ledger edits, no release of old reservations. Comparisons are only valid between cells with the same executed case set; if a stop leaves different sets, the report shows the intersection beside the full table and marks the rest not comparable.

Cost outlook (to be refreshed by section 6): dev linear extrapolation for pilot50 extraction without framing is about $56.24 over four cells (Terra A 27.60, Terra B 22.67, Luna A 3.30, Luna B 2.66), total with spent about $59.58, remainder about $40.42 for framing overhead, answering (250 calls) and retries. Wall time about 5.8 h critical path for extraction (A then B per lane). These are forecasts, not guarantees.

## 6. Pre-pilot framed dev check

`DevCheckPlan` / `DevCheckMeasurement`: on the 3 dev cases (disjoint from pilot), run the real wrapper once per extractor lane and representation (4 extraction runs, 181 segments each lane-rep, about 724 tasks) or, if the owner prefers to save money, a fixed pre-listed subset of segments (open question 4). Then retrieve and answer each dev case in all five cells (15 answers). Record per request: input/output/reasoning tokens, cost, latency, state. Outputs: framed vs unframed token/cost ratio per cell, answering cost per case, updated pilot forecast and stage caps. Hard rules: no judge call, no answer quality or correctness statement, no use of unframed dev records, own sub-ceiling (proposed 5 USD) inside the single 100 USD ledger. Any prompt or wrapper fix found here is made, re-measured, and only then is the pilot manifest frozen.

## 7. Open questions

1. Ordering: is re-ordering the packed units chronologically (selection unchanged) acceptable given E1's score-ordered payload and citation display, or should the pilot keep E1 order and only add date headers? Needs a decision before freeze; it is a cell-neutral rule either way.
2. Raw cell units: canonical E1 arm-C chunks carry no role/date header natively; confirm the wrapper may prepend session date and role (framing text promises them to the model).
3. Framing delivery: separate leading user message vs system/developer slot of each backend; must be identical across Luna and Terra and not alter frozen prompt hashes.
4. Dev check scope: full 4 x 181 framed extraction (about $3.3 again, plus answering) versus a pinned segment subset; Sol/owner choice.
5. Judge attempts and subscription limits for 250 Haiku calls (Opus will measure on dev answers only for latency, not quality); per-stage call cap value.
6. Per-stage caps: split of the remaining about $96.7 across Terra, Luna, answering and a reserve; to be set from section 6 numbers.
7. If the budget forces a subset of pilot50 for Terra, its ids and the identical schedule for compared cells are fixed before their answers; confirm this is preferred over dropping Terra B.
8. Handling of `unparsed` judgments in the headline number: counted as not correct with the count shown (proposed), or rerun with a pre-declared single retry.
9. Whether to add the turn-level hit (via `has_answer` in the private map) as an optional diagnostic; proposed yes, evaluator-only, no effect on scores.
