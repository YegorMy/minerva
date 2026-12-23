# LongMemEval-S (cleaned) importer: types/artifact checkpoint

Status: step 2 delivered (types, no-model audit, deterministic pilot/dev selection, per-case import with round-trip audit, `minerva-lab lme` CLI). Contract: RFC-013 Sol review sections 1-4 (binding) plus the T0022.M288 decisions. No model calls, no change to any existing package. Sections 1-9 are the original contract; section 10 and later describe what was built.

## 1. Scope and non-goals

Input: `longmemeval_s_cleaned.json` (default) or another variant file such as `longmemeval_m_cleaned.json` (`--variant m --dataset-sha256 HEX`; the variant is recorded as `dataset.file`). Output: three strictly separated artifacts plus a manifest. The importer never calls a model. Sampling execution, budget, judge (Haiku via `claude -p`, decided in M288) and execution rows are later stages; only their hooks are typed here. The execution-row key of later stages is `(case, representation, extractor profile, replicate)`; `raw` has no extractor profile.

Model-visible: Sources and Questions. Evaluator-only: Private map and the private audit.

## 2. Artifacts

| Artifact | Content | Consumer | Types |
|---|---|---|---|
| Sources/export | per question namespace: all sessions, roles, content bytes, session times, turn order, opaque ids | ingestion, extraction, indexing | `SourceNamespace`, `SourceSession`, `SourceTurn`, `SessionTime` |
| Questions (`questions.jsonl`) | opaque case id, context ids, question text, `question_date` as query-now | retrieval, answering (after ingestion) | `QuestionRow` |
| Private map (`private-map.jsonl`) | original question id, type, abstention, typed gold answer, answer_session_ids, has_answer turns, opaque to original reverse map | sampling, scoring, audit | `PrivateRow`, `PrivateSession` |
| Manifest `lme-benchmark/1` | dataset pin, importer version, params hash, id scheme, sample hash, artifact digests | everyone; holds no labels | `Manifest` |

Sources never contain: question, `question_type`, gold, `has_answer`, evidence ids, `_abs`, original ids, `question_date`. A unit test asserts that model-visible Go types expose none of these field names.

Manifest pins: dataset repo `xiaowu0162/longmemeval-cleaned`, full revision commit hash (never `main`), file name, sha256 of the raw bytes (`d6f21ea9...3a442`), importer version, `params_sha256` (canonical `Params`: segment bytes, oversize policy, id length), id scheme and `sha256(secret)`, time normalization name, `segmentation/1` spec sha, the imported opaque case ids and their sha256, and the digest of every output file. Execution-stage pins (model profiles, prompts, retrieval, packing, judge, price table, ceiling) live in the later execution manifest, not here.

## 3. Opaque ids

Scheme `lme-id/1`: `id = prefix + "_" + hex(HMAC-SHA256(secret, canonical-json([scheme, kind, question_id, haystack_ordinal, session_id])` for sessions (`[scheme, kind, question_id]` for case and space))[:N]` (N = 32 hex chars, in `Params`). `kind` is `case`, `session`, `space`. Properties:

- The secret is a per-import 32 byte random value kept in the private directory; the manifest records only its sha256. Re-import with the same secret is byte-identical (determinism test); without the secret, ids cannot be linked to `_abs`, type or position, and cannot be brute-forced from the public dataset.
- Session ids are scoped by `question_id` and the original haystack ordinal (so a session id repeated inside one question also gets distinct ids): the same original session id in two questions yields different opaque ids, so namespaces cannot collide or be linked, and no cross-question linkage exists in the model-visible side.
- Case ids and the order of cases in Sources/Questions are in a seeded shuffled order (hash order), not dataset order, so ordinal position does not reveal type blocks.
- Titles/labels given to the Minerva importer are the opaque ids or a fixed generic string; no free text from the dataset except turn content.

Minerva derives its own ids by SHA-256 from `(space, provider, origin, key)` (`internal/app/identity.go`), so conversation, event and context ids in the store and in `e1-export/1` inherit opacity as long as `space`, `origin` and the conversation/message keys are opaque. The importer therefore feeds only opaque keys. Verification of this (grep of the produced export for original ids) is a required audit step.

## 4. Mapping

- One namespace per question instance: one isolated Minerva data directory (`<out>/stores/<opaque space>/`), so retrieval over a case can never see another case. Within it a single space.
- One conversation per haystack session, all sessions, in the order of `(session time, session ordinal)`; never filtered by `answer_session_ids`. One message/event per turn, role preserved (`user`/`assistant`; any other role is an audit error, not a silent mapping), content byte-exact, empty content an audit error.
- Time. The dataset gives one timestamp per session, `"2023/05/20 (Sat) 02:21"`, and `question_date` in the same form. Normalization `lme-time/1`: regexp `^(\d{4})/(\d\d)/(\d\d) \((Mon|Tue|Wed|Thu|Fri|Sat|Sun)\) (\d\d):(\d\d)$`; the date must be a real calendar date and the weekday must match it (mismatch is an audit error); result is `YYYY-MM-DDTHH:MM:00Z`, where `Z` only marks a floating wall clock. No timezone is guessed or applied; arithmetic across sessions uses the wall-clock values as given. `SessionTime` keeps `original` (byte-exact), `normal`, `precision: "minute"`, `basis: "session"`. Every turn inherits its session's time (Minerva `OccurredAt` is required per event, so this is the only option) and no seconds are added. Ordering inside the store is carried by `(session ordinal, turn ordinal)`: sessions by time with ties and equal dates broken by haystack ordinal, turns by original position. The semantics (floating wall clock, unknown timezone, session precision, ordinal turn order) are pinned as the text `lme-framing/1` (`FramingText`, hash in the LME manifest). It is LME-manifest metadata, not a field of `e1-export/1`: the e1 manifest has no such field, and the frozen extractor prompts and input format cannot carry it. A future LME request wrapper (not written now) must deliver exactly this text to the extractor and to the answerer; the frozen E1 formats are not changed.
- `question_date` appears only in `QuestionRow.question_date` (`basis: "query"`) as the answerer's and time-aware retrieval's "now"; host clock never used. Sessions dated after `question_date` are counted in the audit, never removed. The extraction time anchor is the session's own date, not `question_date`.
- Gold, `has_answer` and original ids exist only in `PrivateRow`.

### 4.1 Path to `e1-export/1` (reuse, no production change)

Plan, reusing the existing code unchanged:

1. For each case the importer writes a ChatGPT-export-shaped `conversations.json` fixture into a temp snapshot (one conversation per session; `mapping` is a linear chain in turn order, `current_node` is the last turn, `create_time` = session time epoch seconds for every node, ids opaque) and calls the public `minerva.Service.ImportPath(provider "chatgpt", origin, space)` on the case's own data dir. The `chatgpt` adapter is internal, but the public `Service` exposes it; no adapter change.
2. `minervaexport.Export(Options{DataDir, Conversations: <opaque conversation ids>, SnapshotID, SegmentBytes, InputFormat})` reads the current path through the public API and runs `segment.Build` (`segmentation/1`) to write `e1-export/1` with `artifact.WriteExport`. Conversation ids are `app.ConversationID(space, "chatgpt", origin, key)`; the importer is under `github.com/YegorMy/minerva` so it may use `internal/app` for this pure function.
3. One export directory per case (context_id is the Minerva conversation id, opaque). The export itself is a standard `e1-export/1` and reuses export/segment/runner primitives, but the unchanged `minerva-e1 extract` is NOT an end-to-end LME path: the model would see `Z` times without the framing. An LME wrapper (later stage) is required.

`Part.Time` becomes the session RFC 3339 string in the wire input. All turns of a session therefore carry equal times; the wire format has no granularity flag (see open questions).

### 4.2 Failure semantics

Import is all-or-nothing per run: audit first; any audit error, malformed item, unsupported role, invalid UTF-8, empty session/turn, unparsable date, or oversize beyond the pinned policy aborts with a precise error and writes no export (staging dir, atomic rename, existing non-empty output refused). Oversize turns are handled only by pinned `segmentation/1` slicing (`oversize_policy`), never dropped. Every input turn must appear in the export; a per-case round-trip audit checks one canonical event/part per source turn with identical role, session time and UTF-8 bytes in original order (unique `(event, revision, part)` count equals the turn count), then `segment.Verify` for exact slice coverage, order and bytes; a turn legitimately cut into several slices is not an error.

## 5. No-model audit (`Audit`)

Counts only, no content, written before anything else; includes: questions, unique question ids, haystack list-length mismatches, roles histogram, unparsed dates, weekday mismatches, haystacks not sorted by date, sessions dated after `question_date`, sessions/turns/UTF-8 bytes, max session and turn bytes, min/max sessions per question, empty sessions/turns, invalid UTF-8, turns over the segment limit, duplicate session ids within a question, session id occurrences vs unique ids, unique session contents by exact input bytes (id, date, roles, content). The last two are potential-reuse metrics only: there is no cross-question extraction cache (deferred until verified ref remapping). Type counts, abstention count and answer JSON types go only in the private audit file. A non-empty `errors` list means no export. The counts quoted in M288 (500 questions, 23 867 occurrences, 19 195 unique ids) are to be recomputed, not hard-coded.

## 6. Pilot/dev selection hook (`SamplePlan`)

Executed after the audit, before any model run, on the private side only:

- (Implemented in `sample.go`; spec text `SelectionSpec`, seed `lme-pilot/1:20261109`; input is only id/type/abstention.) Strata: six `question_type` values among answerable questions plus `abstention` (the `_abs` ones). Population counts come from the pinned file.
- Pilot50 = 44 answerable + 6 abstention. For the 44: minimum 3 per type (18), remainder 26 allocated proportionally to actual counts by largest remainder (ties by type name); abstention 6 drawn from all abstention questions. Minimum and rule are in the spec text hashed into `method_sha256`.
- Within each stratum, order candidates by `sha256(seed || "\x00" || original_question_id)` and take the first k. Dev3 = next 3 candidates by the same order from answerable strata (one from each of three largest strata), disjoint from pilot by construction.
- `pilot_sha256`/`dev_sha256` = sha256 of the sorted id lists; plan is committed (private) before any model call; seed is a recorded literal. Strata never reach model-visible artifacts. Report denominators per stratum; macro and population-weighted estimates separately (later stage).

## 7. Tests (this commit and next)

This commit: synthetic 2-question fixture (`testdata/synthetic.json`, typed numeric answer, `_abs` id, same session id `sA` in both questions) decodes and re-encodes; typed answer survives; model-visible types expose no label fields; plan validation stub. Next commit (importer): all turns/roles/dates/bytes preserved; labels and id hints absent from Sources/Questions/export; isolation with colliding session ids; stable order with equal dates; malformed/oversized input yields no partial export; re-import deterministic; a large-session resource-limit case.

## 8. Open questions for review

1. RESOLVED: `lme-framing/1` pinned in the LME manifest; wrapper delivers it later; frozen E1 formats untouched.
2. The chatgpt-adapter fixture route is reuse-only but relies on adapter behaviour for equal `create_time`, role names and `current_node` chains. If the adapter reorders or drops anything, the alternative is a dedicated adapter in `internal/adapters` (a production change; not made). A prototype on the two synthetic items should decide.
3. `app.ConversationID` is internal; using it from `experiments/longmemeval` is legal under Go rules but couples to an internal function. Alternative: list conversations via a public API if one exists (none found).
4. `minervaexport.Export` takes one data dir per call, so N cases means N exports and N `RUN.json` catalogs; does the harness/extract CLI accept per-case export dirs, or should cases be merged into one export (then contexts of different cases share one snapshot and isolation relies on `context_id` filtering in retrieval)? Isolation is preferable; needs a harness check.
5. Does sorting sessions by time (rather than haystack order) matter when the dataset is already date-sorted? Proposal: sort, and the audit reports any reordering.
6. Pilot minimum per type: 3 proposed (44 = 18 + 26); Sol may prefer another minimum. Dev3 choice rule above is arbitrary; confirm.
7. Id secret custody: stored in the private directory; losing it makes the private map the only link. Acceptable?
8. Dataset revision hash and `source`/`LICENSE` pin: not downloaded here; must be filled in from the existing `benchmarks/longmemeval/raw/EXPECTED.sha256`-adjacent record at implementation time.

## 9. Case binding (review T0022.M290)

`CaseBinding` links `case_id` -> `namespace_id` (= Minerva space id) -> `sources_path`+sha256 -> `export_path`+export manifest sha256 -> ordered `ContextBinding{session_id, session_ordinal, context_id}`. Minerva identity inputs are constants (`Provider` chatgpt, `Origin` lme, snapshot id `lme-snapshot/1:<case_id>`), conversation key = opaque session id, message key = `m%04d` of the turn ordinal; none depends on the secret, a temp path or the output path. The private side keeps `PrivateSession.ContextID` and per-turn `TurnRef{ordinal, event_id, revision, part_index, has_answer}` so recall needs neither the secret nor re-derivation. Export context ids are `conv_...` (`app.ConversationID`), not the store's `ctx_...` conversation contexts.

## 10. Step 2 implementation notes

- CLI `minerva-lab lme`: `audit`, `select`, `import` (no model calls). Layout under the root: `public/` (`cases/<case>/{sources.json,export/}`, `questions.jsonl`, `manifest.json`, `audit.json`) and `private/` (`id-secret.hex`, `private-map.jsonl`, `sample-plan.json`, `audit-private.json`). The dataset sha256 is verified against the pin before any output is trusted.
- Import stages everything in `<root>/.staging-import` and moves entries into place only after every case passed the round trip; any failure removes the staging dir.
- Per-case stores are throw-away temp dirs; the public export is the reusable product (retrieval stage rebuilds indexes from it).
- Real-data findings that changed the plan: sessions of a question are NOT always date-sorted (the stable time sort is exercised); the dataset has a few turns with empty content. Empty turns are a hard error by default. Policy `omit-recorded` (flag `--allow-empty-turns`) keeps them in `sources.json` and the private map (`omitted_empty`) but omits them from the store/export, because Minerva does not index empty parts; it is counted in each `CaseBinding` and in `Params.empty_turn_policy`. Choosing the policy is an architect decision.
- A U+FFFD already present in dataset text is valid UTF-8 and is carried unchanged (audit counts it).

## 11. Review round 2 (T0022.M293) changes

- Empty turns: `omit-recorded` is accepted strictly for `content == ""` (no trimming; a session with no content at all is still an error). The turn keeps its ordinal in `sources.json` and the private map (`omitted_empty`, empty event id, revision 0); it is absent from store and export; the count is per case in the manifest and the policy in `Params.empty_turn_policy`. Without `--allow-empty-turns` it is a hard error.
- Plan binding: `import` verifies the plan file in full (strict decode, schema, dataset sha256 equals the input file, pinned seed, method hash, list hashes, and the whole selection recomputed from id/type/abstention only) before any secret or store write. The manifest records `sample_plan` (plan file sha256, seed, method, pilot and dev list hashes); `ImportAll` refuses items that differ from the plan ids.
- Publication: order is private map, cases, questions, and last the public manifest, which is the commit marker. Files are placed with a no-replace hard link, the cases directory with a rename onto a path that must not exist. Any failure rolls back what this call placed, in reverse; entries placed by others are never touched. An interrupted run leaves entries without a manifest: consumers must treat a tree without `public/manifest.json` as not imported; a retry refuses until `--recover` removes those leftovers. Failure injection tests cover every step.
- Public audit carries no evidence-derived field (`has_answer_turns`, answer sessions missing from the haystack are private-only).
- Raw dataset bytes are checked for valid UTF-8 and for unpaired surrogate escapes before JSON decoding (the decoder would silently turn them into U+FFFD); genuine U+FFFD stays unchanged.
- Help: `-h`/`--help`/`help` for the root and each command exit 0 with no file IO.

## 12. Publication and recovery semantics (review round 3)

- Locking: `ImportAll` takes an exclusive non-blocking `flock` on `<root>/.import.lock` before any check, cleanup or write, and holds it through publication and recovery. A second invocation is refused ("busy") and changes nothing. Under the lock, an orphan `.staging-import` or entries without a manifest are crash leftovers; they are removed only with `--recover`, and a committed import (manifest present) is never touched.
- A publication step is visible from the moment its link/rename succeeds, before the directory sync, and is tracked for rollback from then on.
- Failure before the marker (including a sync failure after a step's effect): every placed entry is removed in reverse; retry works.
- Failure at the manifest step: the marker is removed first. If its removal is confirmed durable, the data is rolled back too. If the removal cannot be confirmed durable, the data is kept (marker absent, data present: recoverable with `--recover`) and the error wraps `ErrCommitUncertain`. If the marker cannot be removed at all, the committed tree stays complete and consistent and the error also wraps `ErrCommitUncertain`; data behind a visible marker is never deleted.
- Consumers treat a tree without `public/manifest.json` as not imported.

## Persistent product stores (M4b)

`ImportProductStore(ctx, sources, dataDir)` imports the model-visible `SourceNamespace` from
an existing validated benchmark into a fresh directory, preserving the importer's event and
conversation IDs. All arms of a case use that one store; different cases use different stores.
Existing destinations are refused. A failed import leaves its directory for inspection.

P2 uses the existing `morpheus.Driver` (or `minerva extract`), with the Luna high profile,
`FramingText` in the pinned prompt, this namespace and `QuestionRow.ContextIDs` as scope.
Save the created job ID before running; reopen that store/job on resume. Build evidence and
belief indexes through the existing Service APIs after extraction, with BGE/reranker settings.
A per-case ledger is not a whole-experiment cap: live orchestration must allocate a total cap
before any paid batch. This slice adds no live launcher or new accounting.

Judge composition stays `judgespec.JudgePromptID` → `judgespec.FormatGold` →
`judgespec.JudgeCallRequestV2`. It retains LME's temporal-unit tolerance, update and preference
rubrics, and abstention only for unanswerable cases. Keep gold/types on the evaluator side;
report as Haiku-judged rather than an official LME score. The new store/P2/index integration
is exercised with synthetic sources, SQLite and fake model/embedding implementations only.
