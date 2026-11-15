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
minerva-owner-gists --phase prepare-pilot --from-run ./gists-v1 --data ./temporary/store-b --run-dir ./gists-pilot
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
