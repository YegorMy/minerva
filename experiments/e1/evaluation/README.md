# Frozen E1 evaluation

`minerva-lab e1 eval-*` connects completed extraction runs, deterministic retrieval,
durable answer attempts, blind packets and explicit manual ratings. This is an
experiment harness using the public Runner and adapter contracts. It does not
provide production memory jobs or an automatic semantic judge.

Before any call, agree an `e1-g2/1` manifest. It pins all source exports, a separate
question-only file, gold commitment, private blind-seed commitment, rubric, schedule,
extraction freeze, public model profiles and settings bytes, price table and local
budget policy. The owner-selected extractor for A/B is gpt-6.1-terra high/prompt;
the common A/B/C answerer is gpt-6-luna high/prompt. Load enforces these distinct
roles and each model's tariff key. Manifest price_key is the answerer's key;
extraction's key is in extraction_freeze. Both use one price table. New manifests and extraction freezes require
`"financial_protocol":"e1-local-budget/1"` and omit `ledger_path`. Each extraction
arm and the answer run owns its own `work.db` and independently enforced ceiling;
the sum of their caps is not a global hard cap. Old JSONL runs remain read-only
archives and need their pinned binary for continuation; no automatic conversion occurs. Model-bearing CLI commands verify both the binary SHA256 and its embedded
clean VCS revision. Build the executable from that committed source without edits.
`eval-inspect` only checks data/profile pins offline; it does not check the binary
or server readiness. `evaluation.ValidateGold` is a separate private offline check.

Example (explicit paths; substitute the frozen files and the receipt digest printed by eval-prepare):

```sh
minerva-lab e1 eval-inspect --manifest /private/e1/G2.json
minerva-lab e1 eval-prepare --manifest /private/e1/G2.json --run /private/e1/retrieval --extract-a /private/e1/A --extract-b /private/e1/B
minerva-lab e1 eval-answer --manifest /private/e1/G2.json --run /private/e1/retrieval --receipt-sha256 RETAINED_SHA256 --allow-hosted
minerva-lab e1 eval-blind --manifest /private/e1/G2.json --run /private/e1/retrieval --receipt-sha256 RETAINED_SHA256 --gold /private/e1/gold.json --seed /private/e1/seed --out /private/e1/blind
minerva-lab e1 eval-score --manifest /private/e1/G2.json --blind /private/e1/blind --gold /private/e1/gold.json --ratings /private/e1/ratings.json --out /private/e1/scores.json
```

Retrieval embeds only unit text with the pinned query/document preprocessing. Exact
cosine over the scoped units orders ties by stable ID, takes top 50, and reranks
once. Whole units and citation metadata are packed into at most 8192 UTF-8 bytes;
oversized units are skipped while remaining candidates are considered. A/B use
whole admitted records, without source quotes; C uses canonical projection v2.
The complete family is the case scope, independent of gold spans. Replicates must
exist for every extraction segment in that scope. There is no query rewrite.

Local embedding batches contain at most 32 texts. Index and retrieval operations
each have a 300-second limit, no hidden retry. Durable STARTED markers precede
calls; a missing or syntactically torn terminal becomes an explicit error on resume.
A decodable but schema-invalid result is corruption and fails without recovery. Completed
JSON is atomically published. The retrieval receipt hashes the plan (including
scores and payloads) and used index artifacts (including vectors); retain the
printed receipt digest externally and pass it with --receipt-sha256 to answer/blind.
ReadPlan, RunAnswers and ReviewResults require the expected digest. The receipt is
published before the complete plan; a missing receipt beside an existing plan
fails instead of re-sealing mutable results. This detects corruption relative to
the retained digest, not a writer who replaces every file and the external commitment.

Answer execution commits each attempt and its accounting in its own `work.db`,
using three attempts, 300 seconds,
concurrency two and the frozen backoff. The first valid protocol answer wins;
protocol failures remain separately counted. Empty retrieval is not automatic
abstention. Unknown cost stays reserved. Accepted outputs are revalidated against
the immutable request, current scoped sources and citation allowlist on read.

Only share `blind/review/` with a reviewer. `owner-map.json`, the manifest, seed,
run directory and mapping must stay private. Packet IDs are HMACs with a private
32-byte seed; sorted opaque IDs hide scheduled arm/replicate order. Packets expose
the question, gold claims and their exact source quotes, answer and common citation
contexts. Each citation context is the complete visible source part, deduplicated
and ordered independently of citation order; original citation offsets, lengths
and multiplicity are absent. The same part is shown for a short A/B span and a C
chunk. Expansion outside the frozen context scope is refused. Exact answer refs
stay only in the owner map. A complete staged directory is fsynced then atomically
published, so a failed write does not release a partial reviewer packet set.

Packets omit arm, replicate, unit metadata, profile and timing. Answer style,
which sources were cited, absent/error packets and repeat multiplicity can still
provide clues; this does not promise perfect statistical blinding.

Ratings are JSON `e1-blind-ratings/1`, with `packets_sha256` and `rows`. Each row has
`packet_id`, `status` (`scored` or `needs_review`), `correct`,
`citations_sufficient`, `attribution_correct`, `stale_answer`, `reviewer` and
`rationale`. `citations_sufficient` must be null in this blind phase; the other
boolean metrics may be null. `scored` requires a boolean `correct`;
`needs_review` requires null. Missing ratings stay pending. Duplicate or foreign
packet IDs fail. Source validity is checked mechanically; semantic correctness
requires review. Exact citation sufficiency requires a separate audit of the
private original refs: expanded context can contain support outside the cited
span, so this packet cannot justify that score. The blind scorer rejects a
non-null citation-sufficiency rating; it never labels expanded context as exact
evidence. That audit is not implemented as part of the blind score command.

All frozen rows stay in the report, including errors and unrun cases. Main and
repeat groups are separate. Accuracy is null while any row is unrun or awaiting
review; completed execution errors count as unsuccessful. Reports retain paired
case keys, family/language and expected abstention for later cluster-aware analysis.
Protocol-error attempts, error classes and affected rows over all scheduled rows
are reported separately for each arm/replicate, also in CLI output. These are not
semantic error rates or errors per attempt. Reports do not infer extraction detail loss or unsupported-claim rates automatically.
Provider usage/cost and timings remain in the durable retrieval and answer artifacts;
unknown usage is never presented as zero. Twelve synthetic families do not establish
general superiority. An LLM judge requires a separate protocol and calibration.

Progress goes to stderr; use `--quiet` for model-bearing commands. Help is offline,
accepts `--help` and `-h`, and never opens the supplied inputs.
