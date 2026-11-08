# Frozen E1 evaluation

`minerva-e1 eval-*` connects completed extraction runs, deterministic retrieval,
durable answer attempts, blind packets and explicit manual ratings. This is an
experiment harness using the public Runner and adapter contracts. It does not
provide production memory jobs or an automatic semantic judge.

Before any call, agree an `e1-g2/1` manifest. It pins all source exports, a separate
question-only file, gold commitment, private blind-seed commitment, rubric, schedule,
extraction freeze, public model profiles and settings bytes, price table and shared
ledger. Model-bearing CLI commands verify both the binary SHA256 and its embedded
clean VCS revision. Build the executable from that committed source without edits.
`eval-inspect` only checks data/profile pins offline; it does not check the binary
or server readiness. `evaluation.ValidateGold` is a separate private offline check.

Example (explicit paths; substitute the frozen files):

```sh
minerva-e1 eval-inspect --manifest /private/e1/G2.json
minerva-e1 eval-prepare --manifest /private/e1/G2.json --run /private/e1/retrieval --extract-a /private/e1/A --extract-b /private/e1/B
minerva-e1 eval-answer --manifest /private/e1/G2.json --run /private/e1/retrieval --allow-hosted
minerva-e1 eval-blind --manifest /private/e1/G2.json --run /private/e1/retrieval --gold /private/e1/gold.json --seed /private/e1/seed --out /private/e1/blind
minerva-e1 eval-score --manifest /private/e1/G2.json --blind /private/e1/blind --gold /private/e1/gold.json --ratings /private/e1/ratings.json --out /private/e1/scores.json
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
calls; a missing or torn terminal becomes an explicit error on resume. Completed
JSON is atomically published. The retrieval receipt hashes the plan (including
scores and payloads) and used index artifacts (including vectors); retain the
printed receipt digest externally. This detects corruption relative to that
receipt, not a writer who replaces every file and the external commitment.

Answer execution shares extraction's ledger and uses three attempts, 300 seconds,
concurrency two and the frozen backoff. The first valid protocol answer wins;
protocol failures remain separately counted. Empty retrieval is not automatic
abstention. Unknown cost stays reserved. Accepted outputs are revalidated against
the immutable request, current scoped sources and citation allowlist on read.

Only share `blind/review/` with a reviewer. `owner-map.json`, the manifest, seed,
run directory and mapping must stay private. Packet IDs are HMACs with a private
32-byte seed; sorted opaque IDs hide scheduled arm/replicate order. Packets expose
the question, gold claims and exact source quotes, answer and cited quotes, without
arm, replicate, unit metadata, profile or timing. Writing style may still reveal
clues; this is not a claim of perfect statistical blinding.

Ratings are JSON `e1-blind-ratings/1`, with `packets_sha256` and `rows`. Each row has
`packet_id`, `status` (`scored` or `needs_review`), `correct`,
`citations_sufficient`, `attribution_correct`, `stale_answer`, `reviewer` and
`rationale`. Boolean metrics may be null. `scored` requires a boolean `correct`;
`needs_review` requires null. Missing ratings stay pending. Duplicate or foreign
packet IDs fail. Source validity is checked mechanically; semantic correctness
and citation sufficiency require review.

All frozen rows stay in the report, including errors and unrun cases. Main and
repeat groups are separate. Accuracy is null while any row is unrun or awaiting
review; completed execution errors count as unsuccessful. Reports retain paired
case keys, family/language and expected abstention for later cluster-aware analysis.
They do not infer extraction detail loss or unsupported-claim rates automatically.
Provider usage/cost and timings remain in the durable retrieval and answer artifacts;
unknown usage is never presented as zero. Twelve synthetic families do not establish
general superiority. An LLM judge requires a separate protocol and calibration.

Progress goes to stderr; use `--quiet` for model-bearing commands. Help is offline,
accepts `--help` and `-h`, and never opens the supplied inputs.
