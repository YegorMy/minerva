package g3

const rootHelp = `minerva-lab g3 - G3 cal answer harness, slices 1-3: index, retrieve, preflight, plan, answer, judge, o2, calibrate, compare, report.

Usage:
  minerva-lab g3 index     --root DIR --split S --freeze-sha SHA --store DIR --space ID --cell CELL
                       --embedding FILE --reranker FILE [--extraction FILE] --out FILE [--quiet]
  minerva-lab g3 retrieve  (same flags as index, minus --out/--extraction) --identity FILE --run DIR
  minerva-lab g3 preflight --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...]
  minerva-lab g3 plan      (same as preflight) --out FILE
  minerva-lab g3 answer plan|seal|run|resume|status    answer stage (slice 2): C1 envelope, sealed plan, run.db
  minerva-lab g3 judge export-blind                    blind packets for the judge
  minerva-lab g3 judge run|resume|status               judge stage (slice 3): durable, 3 attempts, 705 calls in total
  minerva-lab g3 judge synthetic                       G12 synthetic cases on the real API judge (metered, own scope)
  minerva-lab g3 price-table anthropic                 price-table/2 for an API judge profile
  minerva-lab g3 o2 export                             sealed O2 sample with fixed gold support
  minerva-lab g3 scope check                           offline: the reader scope equals the canonical split manifest
  minerva-lab g3 source project|project verify|scope    G3 source projection: build and verify source-only stores, write split scope files
  minerva-lab g3 calibrate                             owner-gated calibration of the final judge (slice 3)
  minerva-lab g3 compare                               S1 comparison of the five cells (slice 3, read-only)
  minerva-lab g3 report [--settle]                     run report; --settle closes the allocations (slice 3)
  minerva-lab g3 --help | -h        print this help (every command also accepts --help and -h)

CELL is raw, memory:terra, memory:luna, hybrid:terra or hybrid:luna. Retrieval uses only the
product APIs (SearchEvidence, Recall, Evidence, OpenSpan) under the frozen H1 policy. The answer
stage sends one model request per task through a durable admission and only with an answerer
profile of the owner's choosing; hosted endpoints need --allow-hosted.

Privacy: commands print counts, hashes and codes on stdout (JSON) and progress on stderr; they
never print questions, gold, categories, answers or conversation text. Embedding and reranker
settings must name a loopback endpoint; hosted endpoints are refused. Only answer run/resume
contacts a model.
Unknown flags and positional arguments are errors and nothing is read or written before they
are rejected.

Exit status: 0 on success, 1 on any error (including retrieval failures).
`

const indexHelp = `minerva-lab g3 index - verify a store against the frozen split scope and build its indexes.

Usage:
  minerva-lab g3 index --root DIR --split cal|eval --freeze-sha SHA --store DIR --space ID --cell CELL
                   --embedding FILE --reranker FILE [--extraction FILE] --out FILE [--quiet]

Flags:
  --root DIR         G3 root holding DATA-FREEZE.json and private/ (required)
  --split NAME       split in the freeze (required)
  --freeze-sha SHA   sha256 of DATA-FREEZE.json; any difference is refused (required)
  --store DIR        closed Minerva data directory copy (required). No unmerged WAL is allowed:
                     index a finished snapshot copy, never a live store
  --space ID         space id inside the store (required)
  --cell CELL        raw | memory:terra | memory:luna | hybrid:terra | hybrid:luna (required)
  --embedding FILE   embedding settings (required); the endpoint must be loopback, hosted is refused
  --reranker FILE    reranker settings (required); same rule
  --extraction FILE  JSON {config_id, job_id, report_sha256, holes, plan_unknown}; required for
                     memory and hybrid cells, forbidden for raw
  --out FILE         identity file to create (required); never overwritten, written atomically
  --quiet            no progress on stderr

The store must hold exactly the sources of the split scope (checked before any index is built).
Indexing runs no extraction and writes no beliefs or sources; it builds vector evidence
(raw, hybrid) and vector belief (memory, hybrid) generations through the product API.
Limits: bounded reads for every frozen file; embedding and reranker calls go to the configured
loopback endpoints only.

Output: the identity file (mode 0444) and, on stdout, JSON with the cell, store id, logical
source and snapshot hashes, generation ids, holes and plan_unknown. Progress goes to stderr.
Example:
  minerva-lab g3 index --root ./g3 --split cal --freeze-sha "$SHA" --store ./stores/raw --space g3 \
    --cell raw --embedding emb.json --reranker rr.json --out ./out/raw.identity.json
Privacy: no question or conversation text is printed. The store is modified (index generations
are added); the identity file is sealed.
`

const retrieveHelp = `minerva-lab g3 retrieve - run the frozen H1 retrieval for every question of the split and save the results.

Usage:
  minerva-lab g3 retrieve --root DIR --split S --freeze-sha SHA --store DIR --space ID --cell CELL
                      --embedding FILE --reranker FILE --identity FILE --run DIR [--quiet]

Flags:
  --root, --split, --freeze-sha, --store, --space, --cell, --embedding, --reranker, --quiet
                     as in index
  --identity FILE    the identity file written by index for this store and cell (required); the
                     live store is verified against it before every question
  --run DIR          run directory (required); records go to <run>/private/retrieval/<cell>--<qid>/

Per question: raw does one SearchEvidence plus OpenSpan; memory one Recall; hybrid one Recall,
one SearchEvidence and one Evidence page for the first 5 Recall refs. Policy dense-rerank-v1,
candidates 50/0/50, context cap 16384 bytes of exact serialized payload, whole items only. A
failed, unavailable or stale route is counted as a retrieval failure; it saves only a durable
failure.json (identities and code, no query text and no payload) and never an empty result.
Existing records are never overwritten. Stage files are created with mode 0600 in directories 0700.

Output (stdout, JSON): questions, saved, failed, failures by code, empty reasons by name,
delivered items, policy and store ids. Exit status 1 if any question failed.
Example:
  minerva-lab g3 retrieve --root ./g3 --split cal --freeze-sha "$SHA" --store ./stores/raw --space g3 \
    --cell raw --embedding emb.json --reranker rr.json --identity ./out/raw.identity.json --run ./run
Privacy: payloads and citation maps stay in the private run directory; stdout has counts only.
`

const preflightHelp = `minerva-lab g3 preflight - check the suite and the store identities of all cells; writes nothing.

Usage:
  minerva-lab g3 preflight --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...]

Flags:
  --root, --split, --freeze-sha   as in index
  --identity LIST                 comma-separated identity files from index (required)

Checks: the frozen chain and denominator, every identity's split and scope against the suite
pin, distinct valid cells, and one shared corpus (equal logical source identity) across raw,
Terra and Luna stores.
Output (stdout, JSON): suite pin hashes, number of cells, tasks (denominator x cells), policy id
and the per-cell store ids. It writes nothing and opens no store.
Example:
  minerva-lab g3 preflight --root ./g3 --split cal --freeze-sha "$SHA" --identity a.json,b.json
`

const planHelp = `minerva-lab g3 plan - preflight, then seal the retrieval plan.

Usage:
  minerva-lab g3 plan --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...] --out FILE

Flags:
  --root, --split, --freeze-sha, --identity   as in preflight
  --out FILE    plan file to create (required); mode 0444, written atomically, never overwritten

The plan lists every task (cell x question, opaque ids only) with the suite pin, the policy id
and the per-cell store ids. It carries no query, category or gold.
Output (stdout, JSON): the same summary as preflight plus the plan file hash.
Example:
  minerva-lab g3 plan --root ./g3 --split cal --freeze-sha "$SHA" --identity a.json,b.json --out ./out/PLAN-RETRIEVAL.json
`

const answerHelp = `minerva-lab g3 answer - the cal answer stage: plan, seal, run, resume, status.

Usage:
  minerva-lab g3 answer plan   SUITE --identity FILE[,FILE...] --run DIR --profile FILE [--reserve FILE] [BUDGET]
  minerva-lab g3 answer seal   SUITE --identity FILE[,FILE...] --run DIR --profile FILE [--reserve FILE] [BUDGET] [--ledger FILE]
  minerva-lab g3 answer run    SUITE --run DIR --profile FILE [--reserve FILE] --ledger FILE [--allow-hosted] [--concurrency N] [--quiet]
  minerva-lab g3 answer resume (same as run)
  minerva-lab g3 answer status --run DIR

SUITE is --root DIR --split S --freeze-sha SHA. BUDGET is [--billing metered|subscription]
[--cap-usd 3] [--total-cap-usd 40] [--calls-cap 470].

Flags:
  --run DIR       the run directory holding the retrieval records (from retrieve) and, after seal,
                  PLAN.json and run.db (required)
  --profile FILE  the answerer settings file; its exact bytes are the profile identity
  --reserve FILE  the AnswerReserve price-table/1 for that profile (metered billing). It must apply to a
                  64 KiB input plus framing and 16000 output tokens and may not be below the worst-case cost
  --ledger FILE   aggregate g3-budget ledger; required for metered seal (appends one allocation line) and for
                  run/resume, which verify the allocation's root, run.db instance and plan and refuse a copy
  A cal plan holds exactly the five cells and the full declared denominator; there is no partial mode.
  --cap-usd       answer-stage sub-cap, default 3; seal refuses when attempts x tasks x reserve exceeds it
                  and never raises it
  --allow-hosted  allow a non-loopback answerer endpoint (run only); the key is read from the settings'
                  environment variable name and is never printed

plan   preflights the plan from the durable retrieval records and writes nothing: task counts,
       dispatchable and retrieval_failed rows, reserve, worst case, whether seal would be refused.
seal   writes run.db with every task, appends the allocation line and last PLAN.json (mode 0444,
       atomic, never overwritten): all rows are kept, including retrieval_failed ones. A repeated
       seal fails and changes nothing.
run    dispatches each never-dispatched task once through admission (at most 2 attempts per task,
       concurrency 2, 600 s per call, retry only for the frozen whitelist with the same request).
       Accepted answers are final and are never sent again. A crash leaves running attempts that
       become unknown and keep their reserve. resume is the same call; it only dispatches tasks
       that were never dispatched. Identity drift (profile, prompt, reserve, code, payload,
       query) is refused before any call.
status reads run.db and prints counts; it needs no network and no key.

Output (stdout, JSON): counts by task state, calls and exposure in pico-USD. Progress goes to
stderr. Exit status 1 if any task is not accepted.
Example:
  minerva-lab g3 answer seal --root ./g3 --split cal --freeze-sha "$SHA" --identity raw.json,hybrid.json \
    --run ./run --profile luna-high.json --reserve answer-reserve.json --ledger ./g3-budget/ledger.jsonl
  minerva-lab g3 answer run --root ./g3 --split cal --freeze-sha "$SHA" --run ./run --profile luna-high.json \
    --reserve answer-reserve.json --allow-hosted
Privacy: stdout has counts and hashes only; questions, answers and payloads stay in run.db and the
private run directory.
`

const judgeHelp = `minerva-lab g3 judge - judge inputs and the judge stage.

Usage:
  minerva-lab g3 judge export-blind --root DIR --split S --freeze-sha SHA --run DIR --judge-profile FILE
                                --key-file FILE [--create-key] [--price-table FILE] --out DIR [--quiet]
  minerva-lab g3 judge run          --root DIR --split S --freeze-sha SHA --run DIR --judge-profile FILE
                                --key-file FILE --ledger FILE [--concurrency N] [--allow-hosted] [--quiet]
  minerva-lab g3 judge run          ... --judge-profile API.json --price-table FILE --funding anthropic
                                --anthropic-ledger FILE --max-usd USD [--concurrency N] --allow-hosted
  minerva-lab g3 judge resume       (same flags as run; registers nothing new)
  minerva-lab g3 judge status       --run DIR --judge-plan FILE
  minerva-lab g3 judge synthetic    --run DIR --judge-profile API.json --price-table FILE --funding anthropic
                                --anthropic-ledger FILE --max-usd USD --allow-hosted [--concurrency N] [--round temporal-v3] --out FILE

Flags:
  --run DIR            answer run directory; only accepted answers get a packet and a judge task
  --judge-profile FILE judge runner profile settings: the exact bytes are part of the judge identity
  --key-file FILE      the private blind key (mode 0600); only its commitment is public.
                       --create-key creates it when missing; an existing key is never replaced
  --ledger FILE        aggregate budget ledger: judge run acknowledges the allocation there first and
                       every call verifies it; a settled allocation refuses new calls
  --judge-plan FILE    private JUDGE-PLAN.json written by export-blind or o2 export
  --out DIR            new output directory (never overwritten, written atomically)
  --funding SOURCE     anthropic: an API judge (provider anthropic) paid from the separate Anthropic
                       credit; required for such a profile and not accepted for any other. Without it the
                       legacy behaviour is unchanged: the subscription judge, allocation in --ledger
  --anthropic-ledger FILE  the one Anthropic ledger (absolute path, e.g. .hive-workspace/anthropic-budget/
                       ledger.jsonl). The allocation and its settlement go there and nowhere else; the G3
                       $40 ledger gets no line of the API judge, and --ledger may not be combined with it.
                       The path is part of the run identity: a copied run.db with another ledger is refused
  --max-usd USD        this batch's own sub-cap (plain decimal, above 0, at most 100). Open sub-caps +
                       settled + unknown reserves of every consumer of the ledger stay within $100
  --price-table FILE   price-table/2 pricing the judge profile (hard reserve per call); export-blind and
                       o2 export bind it into the plan, run and resume must give the same table

synthetic sends the pre-written G12 critical cases through the real judge (renderer, parser and the
same metered admission as run: hard reserve per call inside --max-usd and the $100, settle by billing
certainty) in its own scope g3-cal-judge-synth with its own calls cap (the legacy round has a shared cap of 60 calls and
at most two judge versions; the active case set must fit the attempts still left) and its own
allocation in the Anthropic ledger. --run DIR is the run.db directory.
A refusal of a case is a failed case, never a verdict; it is not retried and no case is re-sent after a
restart: running the same command again replays the finished cases without a request. The result file
(--out, never overwritten, 0444) is the one calibrate --synthetic reads, bound to the judge id and the
case set; calibrate refuses a result of another judge or case set, and an API judge's calibration
refuses an unbound one. If a case has no final outcome (budget) no result is written. A proof of the
plumbing only: it makes no semantic claim. Only an anthropic profile is accepted here.
--round NAME picks the synthetic round; without it the legacy round above runs, unchanged. The one
other round is temporal-v3: scope g3-cal-judge-synth-r2 with its own calls cap (48 = 16 cases x 3
attempts), one judge version and its own allocation in the same Anthropic ledger. A run directory
belongs to the round that created it (resume with the same --round; the other round is refused,
nothing is written); an unknown round is refused with
no database or ledger write, no key lookup and no provider call (the profile and price table are read first).

export-blind writes <out>/blind-packets.jsonl (0444) and <out>/private/JUDGE-PLAN.json (0400). A
blind packet holds exactly: blind_id, query, required_claims, prohibited_claims, answerability,
rubric, answer, abstained. It never holds the cell, extractor, model, cost, path, citations,
context, task id, attempt history or an old verdict. export-blind runs no judge.

run sends one request per accepted answer through a durable admission in the same run.db as the
answers: at most 3 attempts per task, 300 s per call, concurrency 2, retry only for transport,
http_status, malformed_response, malformed_json and schema_violation with the same request. The
first parsed verdict is final; an explanation defect never costs another call; a verdict outside
yes|no is unparsed; failed, unknown, unrun and budget_blocked stay distinct and are never a
semantic no. All judge versions share one scope and 705 calls in total (cal); an eval plan has its own scope g3-eval-judge with a cap sealed as 3 x the scheduled tasks of the answer plan (not the accepted ones); at most one amendment
of the judge is allowed. resume is the same call: finished tasks replay without a request.

An API judge (provider anthropic, e.g. claude-haiku-5-5, effort medium, native schema) is metered:
before every call the hard reserve of the price table (the 1M-token context cap as the prompt bound
plus max_output_tokens, at the dearest tier) is reserved atomically inside --max-usd, the calls cap
and the $100 of the ledger; a refusal sends nothing. After the response the real cost is booked from
the typed billing basis: chargeable books the tariff, free_proven books 0, uncertain keeps the reserve
as unknown until reconciled. A capped retry never creates new budget and a restart keeps unknown
reserves. A refusal is a failed task (never a verdict, never retried, no fallback); unknown_outcome is
never re-sent. The key is read from MINERVA_ANTHROPIC_API_KEY (never ANTHROPIC_API_KEY) only by the
backend, after all local checks, and is never printed, logged or stored. The judge profile is the exact
bytes; an API profile is a new judge identity, and the CLI judge's calibration is not transferred.
Output (stdout, JSON): counts of yes, no, unparsed, failed, unknown, unrun, budget_blocked, calls.
Example:
  minerva-lab g3 judge run --root ./g3 --split cal --freeze-sha "$SHA" --run ./run \
    --judge-profile haiku-cli.json --key-file ./private/blind.key --ledger ./g3-budget/ledger.jsonl
  minerva-lab g3 judge run --root ./g3 --split cal --freeze-sha "$SHA" --run ./run \
    --judge-profile haiku-api.json --price-table ./price-table.json --key-file ./private/blind.key \
    --allow-hosted --funding anthropic --anthropic-ledger "$PWD/.hive-workspace/anthropic-budget/ledger.jsonl" --max-usd 5
Privacy: the blind export carries gold claims for the judge; keep the private directory private.
`

const calibrateHelp = `minerva-lab g3 calibrate - owner-gated calibration of the final judge on the sealed O2 sample.

Usage:
  minerva-lab g3 calibrate --root DIR --split S --freeze-sha SHA --run DIR --judge-plan FILE
                       --owner-labels FILE --synthetic FILE [--sonnet-labels FILE] [--defects FILE]
                       [--out FILE] [--quiet]

Flags:
  --judge-plan FILE    private JUDGE-PLAN.json from o2 export (it holds the sealed sample)
  --owner-labels FILE  JSON lines {"blind_id":...,"label":"yes|no|uncertain"}: the human reference
  --sonnet-labels FILE the Sonnet reference, same format; counted separately, it never satisfies the gate
  --synthetic FILE     JSON {"run":true,"total":N,"passed":N,"failures":[...]} of the critical cases
  --defects FILE       JSON array of rubric dispositions {"id","status":"open|closed"}
  --out FILE           also write the calibration (never overwritten)

The gate passes only with at least 20 decisive owner labels, at least 90% agreement, all synthetic
critical cases passed and no open rubric defect. Otherwise the status is exploratory. Duplicate,
out-of-sample and invalid labels are listed and cannot reach the minimum; unparsed, failed,
unknown and stale judge outcomes stay in the denominator. A fake judge on the synthetic cases
proves the plumbing only, not that the rubric is semantically valid.
Output (stdout, JSON): status, confusion counts (fp, fn, agree, unparsed, uncertain), slices, gate. For an O2 policy v2
sample it also carries fp_coverage: how many substantive (non-abstained, non-empty) entries have a human 'no' with a
current judge verdict; with none the note says "FP on substantive errors not tested" (never "FP rate 0").
Example:
  minerva-lab g3 calibrate --root ./g3 --split cal --freeze-sha "$SHA" --run ./run \
    --judge-plan ./out/o2/private/JUDGE-PLAN.json --owner-labels owner.jsonl --synthetic synthetic.json
Privacy: output holds counts, hashes and blind ids; never questions, gold or answers.
`

const compareHelp = `minerva-lab g3 compare - the S1 comparison of the cells; read-only.

Usage:
  minerva-lab g3 compare --run DIR --judge-plan FILE [--calibration FILE] [--stages FILE]
                     [--guardrails FILE] [--root DIR --split S --freeze-sha SHA] [--quiet]

Flags:
  --calibration FILE  the calibration of the final judge; without a passed gate the status is exploratory
  --stages FILE       JSON array of shared stage costs (extraction, index, retrieval); unknown stays a flag
  --guardrails FILE   JSON array of guardrail dispositions {"id","status":"closed|open|accepted_risk"}
  --root/--split/--freeze-sha  all three together: also computes gold support coverage (a diagnostic)

Primary figure: correct / all scheduled (47 per cell on cal); every planned task stays in the
denominator. Shows attempted, valid, abstentions, judge-eligible, judged yes/no/unparsed/failed/
unknown/unrun, budget and retrieval failures, a range for unresolved judge outcomes, paired
wins/losses/ties by question with missing apart, and the selection: hybrid correct, then
measured full cost, then latency; unknown cost or latency never wins a tie. Open guardrails make it
conditional. A calibration or outcomes of a different final judge are refused.
Output (stdout, JSON): the report; counts, hashes and codes only.
Example:
  minerva-lab g3 compare --run ./run --judge-plan ./out/o2/private/JUDGE-PLAN.json --calibration cal.json
Privacy: no questions, gold, answers or conversation text are printed.
`

const reportHelp = `minerva-lab g3 report - the run report; --settle closes the allocations.

Usage:
  minerva-lab g3 report --run DIR [--judge-plan FILE] [same flags as compare] [--quiet]
  minerva-lab g3 report --run DIR ... --settle --ledger FILE [--anthropic-ledger FILE]

Without --judge-plan the report is answer-side only. Read-only unless --settle is given.
--settle closes the allocation of the answer scope and of the judge scope under the run lease
(a run in progress refuses it), then appends one settlement line per allocation to the aggregate
ledger, bound to the sha of the final report. It is idempotent: a second call writes nothing.
After it, answer resume and judge resume refuse new calls; late results can still be reconciled
and unknown reserves stay held.
Each allocation is settled in the one ledger recorded in its scope: the answer scope in --ledger, an
API judge scope in its Anthropic ledger. --anthropic-ledger only checks that recorded path (a
different one is refused before anything is closed); it never selects a ledger.
A standalone synthetic run (a --run directory made by judge synthetic, with no answer plan) is reported
and settled the same way: report --run DIR shows the synthetic scope; report --run DIR --settle
[--anthropic-ledger FILE] closes it explicitly (never automatic: an amendment may still need it)
in its recorded Anthropic ledger. --ledger (the G3 budget) is refused there. A run.db that holds other
scopes but lost its answer plan is not routed this way: it is an error, never a synthetic-only report.
Output (stdout, JSON): the report, including each scope's allocation state, calls and exposure. When
a stage is funded from the Anthropic ledger it also carries an attribution: total_attributed_pico is
the sum of all metered stages, charged_to_g3_budget_pico only the g3-openai part, and the anthropic
part is its own line in by_funding (attributed to this run, paid from the Anthropic credit). A
subscription stage stays unpriced: its USD is unknown, never zero and never API dollars.
Example:
  minerva-lab g3 report --run ./run --judge-plan ./out/o2/private/JUDGE-PLAN.json --settle --ledger ./g3-budget/ledger.jsonl
Privacy: no questions, gold, answers or conversation text are printed.
`

const o2Help = `minerva-lab g3 o2 - the human reference sample (O2).

Usage:
  minerva-lab g3 o2 export --root DIR --split S --freeze-sha SHA --run DIR --judge-profile FILE --key-file FILE
                       --store DIR --space ID [--n 30] [--price-table FILE] --out DIR [--quiet]
                       [--policy cell-quota --per-cell K --core-per-cell C [--cells a,b,...]]

Flags:
  --n N       packets to select (default 30); fewer available answers are recorded, never padded
  --policy P  v1 (default: greedy over --n packets, unchanged) or cell-quota (the eval sample)
  --per-cell K, --core-per-cell C, --cells LIST   cell-quota only: every listed cell (default: the five
              cells) gets K packets, the first C of them from non-abstained non-empty answers; N is K x cells
  --store DIR a closed Minerva store copy of the split, used only to read the fixed gold support text
  --space ID  space id inside the store
  other flags as in judge export-blind (the key file must already exist)

Selects the sample before any label exists: metadata-only strata (cell, category, answerability,
abstained), greedy toward the least represented value, ties by the keyed blind id; no verdict,
winner or cost is used. Writes <out>/o2-packets.jsonl (0444): each packet is a blind packet plus
the fixed gold support text of its question (never taken from the answer's citations), and
<out>/private/O2-SAMPLE.json and JUDGE-PLAN.json (0400). Nothing is overwritten.
cell-quota picks per cell: first up to C packets spread over category and answerability from
non-abstained, non-empty answers (a structural proxy, never a statement about correctness), then the
rest of the K positions from everything left in the cell, spread over category, answerability and
abstention. Every packet is a different task; the answer text plays no part. A cell with fewer
packets than K is recorded as a shortage, never padded or filled from another cell; core shortfall is
reported separately. The policy and its numbers are part of the sample identity.
Output (stdout, JSON): packets, requested, available, sample id, judge plan id (cell-quota adds policy_version,
core_selected, core_target, shortage, core_shortfall).
Example:
  minerva-lab g3 o2 export --root ./g3 --split cal --freeze-sha "$SHA" --run ./run --judge-profile haiku-cli.json \
    --key-file ./private/blind.key --store ./stores/raw --space g3 --n 30 --out ./out/o2
`

const scopeHelp = `minerva-lab g3 scope - offline scope gates; writes nothing.

Usage:
  minerva-lab g3 scope check --root DIR --split S --freeze-sha SHA --split-manifest FILE

Flags:
  --root, --split, --freeze-sha  the frozen suite, as in preflight
  --split-manifest FILE          the canonical private split manifest ({"families":[{"split","conversation_ids"}]})

Checks that the sha256 of the split manifest is the one pinned in the data freeze, that the dev, cal and
eval conversation sets of the manifest are free of duplicates and pairwise disjoint, and that the
conversations of the split's packs (the union over all of them) equal the manifest's ids for that split
exactly: an id of another split, a missing one or an extra one is refused. Run it for cal and for eval.
Output (stdout, JSON): split, conversations, denominator, split_manifest_sha256, scope_sha256, freeze_sha256, and arbiter_accepts only when > 0:
the number of matched sealed arbiter (A) accept decisions, which is not necessarily the number of needs_review
overrides (an accept on an already accepted verdict counts too).
Example:
  minerva-lab g3 scope check --root ./g3 --split eval --freeze-sha "$SHA" --split-manifest ./g3/private/split-manifest.json
Privacy: counts and hashes only; never a conversation id, question or gold.
`

const priceTableHelp = `minerva-lab g3 price-table - the price table of an API judge profile.

Usage:
  minerva-lab g3 price-table anthropic --profile FILE --model MODEL [--profile FILE --model MODEL ...]
                                   [--max-output-tokens N] [--max-input-bytes N] --out FILE

Flags:
  --profile FILE        the exact runner profile settings (provider anthropic); its effective profile
                        digest keys the entry. Repeat it, each with its own --model in the same order,
                        for a second entry (the Sonnet reference) in the same table
  --model MODEL         must equal the model of that profile and be a pinned Anthropic model
                        (claude-haiku-5-5, claude-sonnet-5-5)
  --max-output-tokens N optional; must equal the profile's max_output_tokens (at most 128000), otherwise the
                        table would not cover its calls: refused. Default: the profile's value
  --max-input-bytes N   applies_when input byte cap recorded in the entry (default 131072, the judge cap)
  --out FILE            new file, never overwritten, written atomically (0444)

Writes {"version":"price-table/2","entries":[...]} with the entries sorted by profile digest and one
trailing newline, so the same inputs always give the same bytes. The entry carries the pinned tariff and
the hard reserve (1M-token context cap as the prompt bound plus max output tokens at the dearest tier).
The result is checked with Parse and Reserve for each profile before it is written.
Output (stdout, JSON): sha256 of the file, price_table_id, and per entry the model and reserve_pico.
Example:
  minerva-lab g3 price-table anthropic --profile haiku-api.json --model claude-haiku-5-5 \
    --profile sonnet-api.json --model claude-sonnet-5-5 --out price-table.json
Privacy: no key is read; the profile holds only the name of the key variable.
`
