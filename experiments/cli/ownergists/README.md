# Owner version B: source-backed retellings

Throwaway owner-bench tool. Operates only on a destination named `store-b`, copied
from idle A under its existing shared lock. A is never opened by a writing phase.
No extractor, schema migration, graph DB or answerer behaviour is added.

```sh
go build -o /private/tmp/minerva-lab ./cmd/minerva-lab
/private/tmp/minerva-lab owner gists --phase prepare \
  --data /absolute/owner-bench/store-b --run-dir /absolute/owner-bench/gists-v1 \
  --p2-job /absolute/owner-bench/ingest/full-job.json \
  --runner-config /absolute/runner-luna-high.json --price-table /absolute/luna-price.json
# Only after the architect's live OK:
/private/tmp/minerva-lab owner gists --run-dir /absolute/owner-bench/gists-v1 --phase run --allow-hosted
/private/tmp/minerva-lab owner gists --run-dir /absolute/owner-bench/gists-v1 --phase index --embedding-config /absolute/bge-m3.json
```

Prepare reuses authorized P2 captures and current canonical P2-owned fact revisions.
Groups are2–3 adjacent windows of one conversation; a single-window conversation
gets one group. No cross-conversation concatenation. Up to32 fact statements enter
the input in window round-robin order, with omissions reported. Raw source windows
remain complete. Exact input is at most64KiB; input+instructions+schema+4096 must
fit the pinned69632-byte price bound. The private PLAN.json contains source/fact
text and refs. Only count/estimate metadata is printed. Prepare allocates nothing,
reads no credentials and does not change the store; its output directory must be new.

Fresh B runs use a standalone run.db scope with its own $1.50 cap (no external ledger); owner-gists/1 plans are refused, so prepare a new run directory, existing
rundb/attempt admission, max1 paid attempt/group and up to16 parallel calls. Waves
join before canonical writes; temporary reserve pressure retries admission after
settlement. No model retry for unknown/invalid output. Accepted output is durable
before Remember. Each note is assistant-attributed, inferred, active, linked to
selected exact fact refs through Premises, and to validated source spans through
Evidence. Invented/duplicate refs, absent/nonunique quotes and stale premises are
rejected. Source ranges and current fact text are checked before admission; source
and premise access are rechecked by the canonical write. Note RequestIDs bind plan
and group, making replay idempotent. Cancellation joins calls; unknown reserves stay.

REPORT.json is a private manifest of gist refs, deterministic order, conversation,
context, source time range, source windows, Premises and spans, plus counts/money.
It contains no gist/source text. It prepares future cosine/temporal neighbours;
no neighbour graph/tool is built here. Invalid/non-final/missing gists produce a
nonzero run result after the report is saved. Repeat run with the same paths to
replay accepted outputs and apply them; it does not resend unknowns.

Spend is the run.db exposure (known, unknown and open reserves), printed by run and saved in REPORT.json. There is no settle phase. Plans from `owner-gists/1` are refused; prepare a new run directory.
Index uses loopback only and rebuilds all B belief vectors, including notes: this
is a mixed index, **not gist-first**. A's index is untouched. Entity/topic nodes,
new recall filters, neighbours and search timestamps are outside this slice.

All private output files0600/directories0700. `--help`/`-h` are side-effect-free;
errors never print source, model output or credentials. ETA uses the old P2 mean,
not a measured gist latency, and excludes wave-tail latency and local indexing.

Diagnostic pilot after a partially rejected run (offline preparation):

```sh
minerva-lab owner gists --phase prepare-pilot --from-run ./gists-v1 --data ./temporary/store-b --run-dir ./gists-pilot
```

This selects at most 20 original protocol-error groups in alternating 1/2/3-window
order. Accepted and unknown groups are excluded. It makes no calls;
the new plan pins a $0.10 cap and uses a separate temporary copy of A,
never the original B directory. Fresh full B plans use a $1.50 cap. The original
run directory is unchanged. Run/index use the same explicit commands with
the new run directory. No further retry is automatic.

Every schema-valid model response is saved in private run.db before support
validation, including rejected responses. `ErrorCodes` reports fixed counters for
summary/fact/evidence limits, unknown or duplicate facts, unknown aliases, missing
or ambiguous exact quotes, duplicate spans and native-write validation. No quotes
or summaries are printed. Exact and unique quote validation remains unchanged.

After a pilot, `--phase diagnose --run-dir DIR` replays saved replies read-only
with the current quote resolver and verifies every accepted span with canonical
OpenSpan. It prints only counts and fixed reason codes; no model call,
canonical write or provider mutation. New plans pin their own prompt and
`gist-quote/2`; old plan fingerprints and exact-only replay semantics are preserved.

The resolver tries exact matches first, then whitespace, typography, Markdown and
Unicode case folding. Every fallback must be unique within the supplied alias and
maps back to a contiguous range of the original UTF-8 source. It rechecks the
normalized original range, including fold expansions. Ambiguous quotes, unknown
aliases, paraphrases and cross-alias matches stay rejected. Source bytes are never
rewritten. The prompt requests 1–3 short verbatim quotes with original formatting.

## Full-store OpenAI Batch

The sync phases above remain the small `store-b` bench. Batch phases accept the
explicit owner-selected store and use `owner-gists-batch/1`: a thin PLAN.json, with
ordered private group records and all work/money in the same run.db. No funding
bridge or product-store ledger is created.

Create a parent manifest with authorized parent job IDs and exact expected installed
window/conversation counts; optional Beliefs pins the distinct owned fact revisions:

```json
{"Jobs":["xjob_..."],"Windows":22006,"Conversations":13722,"Beliefs":221498}
```

Selection uses complete installations at the current work epoch under the parents'
unique configs, including a config split across A/B jobs. All windows must match
the manifest; stale, unreadable or oversized single windows fail preparation.
Groups stay within a conversation/config and adjacent ordinals; use up to3 windows
(4 become2+2), splitting further if needed to preserve the complete64KiB input.
The prompt/schema,32-fact round-robin selection, omission counts and gist-quote/2
resolver are the same as the bench. No window is silently skipped or truncated.

The runner JSON must use provider `openai-batch`, native schema, gpt-6-luna high,
and max_output_tokens16000. The Batch profile/fingerprint and its explicit price
and worst-case reserve entries differ from sync. No half-price multiplier is used.

```sh
minerva-lab owner gists --phase batch-prepare --data /absolute/selected-store \
  --run-dir /absolute/new-gists-batch --parent-jobs /absolute/parents.json \
  --runner-config /absolute/luna-batch.json --price-table /absolute/luna-batch-price.json \
  --cap-usd 73.83
minerva-lab owner gists --phase batch-shard --run-dir /absolute/new-gists-batch --shard wave001
# After the owner's live GO, explicitly send this frozen shard:
minerva-lab owner gists --phase batch-submit --run-dir /absolute/new-gists-batch --shard wave001 --allow-hosted
# Poll once; repeat later if pending or a GET failed:
minerva-lab owner gists --phase batch-collect --run-dir /absolute/new-gists-batch --shard wave001 --allow-hosted
minerva-lab owner gists --phase batch-apply --run-dir /absolute/new-gists-batch
minerva-lab owner gists --phase batch-status --run-dir /absolute/new-gists-batch
# Explicit next shard after settlement releases enough reserve:
minerva-lab owner gists --phase batch-shard --run-dir /absolute/new-gists-batch --shard wave002
# After all desired apply phases, rebuild the mixed belief index separately:
minerva-lab owner gists --phase batch-index --run-dir /absolute/new-gists-batch --embedding-config /absolute/bge-m3.json
```

Offline prepare reads no credentials, reserves nothing and makes no requests.
Its estimate separates heuristic cost, total worst-case reserves, initial budget
waves and byte-limited shards. Uploads are capped at16MiB (and50000 requests), so
only one shard plus its multipart copy is held in memory. One immutable run cap
covers every shard. Actual settlements/unknown holds determine later capacity;
several24h completion windows may be needed. A repeated shard name never takes
new groups; choose an explicit new name for further unassigned work.

Submit atomically queues attempts/reserves and an opaque64hex custom-ID mapping.
It saves create intent before the request. After a lost Create reply/restart,
submit only searches for that file/plan/shard: exactly one match resumes, zero or
multiple retain holds and fail. It never blindly creates another paid batch.
Network/collector cancellation is not remote cancellation. Downloaded files are
private, fsynced and atomically renamed before line-wise decoding. A partial GET
can be retried. Replayed results cannot book twice; conflicting IDs/lines fail.
Invalid support is still charged and its schema-valid response is retained.
Missing terminal results remain unknown with reserves; terminal status alone
is not a refund. No model retry or unknown resend is automatic.

Apply rechecks complete source spans and selected current premises after provider
latency, then writes inferred notes through native Remember. RequestIDs survive a
crash between Remember and its local receipt. Progress is in run.db, with metadata
REPORT.json and streamed NODES.jsonl; no full Nodes/input array or global2min apply
timeout. Resume partial apply with the same command. An interrupted offline prepare
has no published plan; prepare into a new directory. Source/results remain private
mode0600, directories0700. Stdout/errors contain metadata only.
