# M0b evidence retrieval

## Belief retrieval

`BuildBeliefs` uses the same `IndexStore` with separate `belief_lexical` and
`belief_vector` generations, plus `BeliefIndexSource` for the canonical scan.
The root service exposes `BuildBeliefIndex`, `ActiveBeliefGeneration` and `Recall`.
The pinned `ru-en-belief-statement` projection normalizes a whole Statement using
the lexical algorithms below, without splitting it or adding source quotes.
Its default maximum is 64 KiB (custom profiles may lower it to at least 4 bytes).
Unknown algorithms, oversized Statements and source `ExpectedManifestSHA256`
requests are refused. Metadata stays canonical and is returned beside the text.

Each scan reads at most eight heads and 4 MiB of stored bodies. Roots include all
historical revisions and transitive premises; storage recomputes them in the
document-write transaction instead of trusting the supplied list. The pending
buffer counts serialized documents, roots included, plus dense input bytes;
it flushes before exceeding 256 documents or 1 MiB (one larger document flushes
alone). Known-ineligible heads may be omitted. Any unverified/denied/unknown-status
skip refuses publication. Memory/control changes or active-generation CAS failure
also refuse publication and retain the previous active generation. Ordinary
Remember does not invalidate source generations; a source import alone does not
invalidate belief generations. Deletion purges projections and vectors by source
roots and by quarantined belief IDs, including roots added after an index build.

Before embedding, canonical OpenMemory reads and a final FilterCurrentMemory
check protect the prepared batch. Stale-but-current heads with readable roots
may be indexed, but Recall never emits stale text. No storage transaction spans
a provider call, and adapter failures have no implicit fallback.

Recall supports `auto-v1`, `dense-only-v1` and `hybrid-rrf-v1` over belief routes.
Auto chooses dense-only whenever a vector generation exists or was explicitly
pinned; only confirmed absence permits hybrid. Hybrid uses lexical and vector
belief indexes, never the source exact route. Identifier-priority is unsupported;
SearchEvidence retains its existing strategies.
One to eight UTF-8 queries, each at most 2 KiB, are trimmed, deduplicated and sorted.
Each route/query contributes `1/(60+rank)`; fusion retains at most 512 candidates.
A failed route contributes no candidates, while successful hybrid routes survive.

Explicit `rerank-v1` (dense + lexical union) and `dense-rerank-v1` use the existing
immutable SearchProfile/reranker binding. Each normalized query has its own pool,
deduplicated by exact MemoryRef, with the profile's route K and MaxPairs bounds.
Canonical OpenMemory then FilterCurrentMemory verifies current revision, transitive
freshness and policy immediately before submission; requested statuses are filtered
before any document text reaches the adapter. Only whole canonical Statements are
submitted, without metadata or source quotes. No transaction spans provider work.
The adapter's pair bound is authoritative: a rejected/oversized pair fails the
whole request, without clipping, query concatenation or fallback.

Within-query scores sort descending, ties by the canonical MemoryRef JSON key.
Across queries only these ranks enter RRF k=60; raw scores are never mixed, even
for the same profile. RRF uses float64 sums in the fixed sorted-query order. The
MemoryRef tie-break applies to exactly equal computed sums; mathematically equal
sums can differ by floating-point rounding and then follow the computed order.
The final fusion cap remains 512, with `fusion_candidates`
coverage if exceeded. Required candidate-route or reranker failure in any query
clears all output, including earlier successful queries. Auto remains unchanged.
Snapshot identity includes normalized request, SearchProfile ID, generation and
projection IDs, before/after watermarks and `belief-rerank-query-rrf@1` fusion.

Rerank coverage counts (query, MemoryRef) pairs: pool cap = MaxPairs times unique
queries; pooled/submitted/pre-drops are summed, with mutually exclusive status,
stale, denied and deleted pre-call drops. Index-side protected candidates have only
an aggregate cut, so no hidden IDs or invented drop attribution are exposed.
PostFiltered counts submitted pairs removed in final canonical/current checks;
fusion/output-budget cuts do not count as post-filtering. A moving watermark
invalidates every submitted pair for this response. Usage is summed field by field;
any unknown/invalid/overflowing contribution makes that field unknown, never zero.
Empty calls are skipped with known zero work. The source-span observer is not used.
A canonical `ErrNotFound` or `ErrConflict` is classified as a stale candidate
(`freshness_stale` cut), while explicit denial/deletion gives `protected_candidates`.
This classification also applies to plain Recall through the shared reader.
An identity mismatch, empty/non-UTF-8 Statement or unexpected canonical read error
aborts the whole response; before a reranker call this reports `canonical_read_failed`.

Every final candidate is opened canonically and checked again before emission,
including after reranking. Only current heads with verified freshness and the requested status survive. Defaults
are active, disputed and completed; explicit known statuses may include candidate
or terminal heads. Validity dates and disputed status remain explicit, rather
than being reinterpreted as truth. Resolution is `full`; the distance is unknown
(`position_unknown`). Historical mode, non-belief kinds, position and continuation
are unsupported. Output defaults to 20 items / 8192 UTF-8 bytes, bounded by
100 / 65536, counting each serialized item with metadata. All queries share this
budget. Whole items are never shortened. Truncation always explains why no
continuation is available.

Coverage carries effective strategy, generations/profiles and memory/control
watermarks. Pending is unknown. Stale generations can still return canonically
current hits with lagging coverage; a memory/control change during the call
clears the prepared text rather than claiming a stable current result. Snapshot
identity includes principal, normalized filters/queries, budgets, effective routes
and the observed watermarks. These bounds are correctness limits, not measured
large-corpus performance or semantic-retrieval quality claims.

An oversized item is skipped and smaller lower-ranked items may fill the remaining
byte budget; items are never truncated. Freshness/protection/candidate cuts give
`partial_index` when empty, while pure output-budget exhaustion gives
`budget_exhausted`. No refill or continuation is attempted.

## Evidence routes

The root service creates `retrieval.New(indexStore, service, embedder)` after its
own construction. `EvidenceReader` uses the root API's `OpenSource`, `OpenSpan`,
`OpenConversation` and `SearchSources`; a `storage.Repository` needs an adapter
because its source read is named `OpenEvent`. This package never imports the root
package and never accesses SQL or an on-disk database directly.

`Build` accepts an empty `BuildRequest.Projection` as the pinned default. It
indexes `text` and `tool_result` parts with nonempty text, preserving their source
revision, part number and UTF-8 byte bounds. The default window is 1024 bytes with
at most 128 bytes of overlap, aligned to rune boundaries. It is a byte window,
not a sentence boundary; long words can span windows. Size limits are 4..65536
bytes per window and 100000 chunks per event, counted across all its parts. Source
scan is 32 events/8 MiB per batch; an event above the batch budget is read alone,
up to the 256 MiB store ceiling. An event above that ceiling or above the chunk
limit fails the generation, retaining the previous active index. No hidden
skipped-source completeness claim is made.

Chunks accumulate in one pending buffer that spans events and scan pages, in exact
scan order. It is written (`PutDocuments`) and, for vector builds, embedded in one
request and stored (`PutVectors`) when the next chunk would exceed 256 chunks or
1 MiB of summed chunk source bytes (a chunk above the byte cap is flushed alone),
and once more at end of scan, before the manifest check and publication. A failed
flush fails the generation; the previous active index is kept. The caps are fixed
internal constants.

The lexical projection applies NFC, Unicode lowercasing and pinned Russian and
English Snowball stemmers. It drops no stop words or negation. Digit/underscore
identifiers, camelCase and mixed Latin/Cyrillic words are preserved as single
case-folded hex tokens instead of being stemmed. This does not rewrite canonical
source text. Stemming is not lemmatization: for example, the pinned Russian
algorithm does not conflate `память` and `памяти`. No fixture-specific dictionary
patch hides that limitation. Profiles containing unknown algorithms are refused.

Dependencies: [kljensen/snowball v0.10.0](https://github.com/kljensen/snowball)
(MIT) and [golang.org/x/text v0.39.0](https://pkg.go.dev/golang.org/x/text)
(BSD-3-Clause). The x/text version includes the fix for
[GO-2026-5970](https://pkg.go.dev/vuln/GO-2026-5970). Dependency versions and the Go
Unicode-table version are part of the projection profile identity.

Embedding adapters receive original chunk text with DocumentPrep, and query text
with QueryPrep, already applied once by retrieval. They must not apply the prefix
again. `KindDocument`/`KindQuery` still identify request purpose. Each call uses the
fixed profile; a different injected profile makes that route unavailable. Wrong
vector shape, non-finite values, zero cosine vectors and invalid declared norm
are refused. No silent normalization or provider fallback occurs.

Evidence builds store the verified manifest digest on the published generation.
An unchanged epoch, projection and compatible embedding policy can reuse the
active generation and its manifest. With a changed corpus the builder hashes the
prepared document bytes and copies matching vectors from the previous active
generation of the same space, model profile and input limits. The CLI receipt
counts copied vectors and provider calls separately. OpenAI-compatible and fake
adapters identify their input policy. Other adapters and pre-019 generations
use fresh embeddings. A host policy gate requires scanning the sources again
because its decisions can change independently of database watermarks.

The builder checks both watermarks on every source page and seals only after EOF.
Storage performs the final CAS against those watermarks and the caller's
ExpectedActive. The same transaction retains the immediately preceding generation
and collects older retired generations of the same space and kind. On failure/cancellation it attempts a bounded failure-marker
write using a non-cancelled context. Source bodies, projections and provider error
details are never printed by this package.

Search resolves generation IDs/profiles once. Explicit `hybrid-rrf-v1` combines:

- Original literal FTS (at most 100 events, yielding whole textual-part spans).
- Normalized lexical generation (at most 512 chunk candidates).
- Dense generation (at most 512 chunk candidates).

Reciprocal-rank fusion v1 uses `1/(60+rank)` per route, deduplicating exact span
locations within a route. Overlapping but different spans remain different
candidates; they are not independent factual support. Fusion retains at most
512 candidates. Current source/deletion/policy filtering happens before output
limits. Storage's vec0 boundary ties may select different equally distant
candidates; this version does not promise deterministic tie membership at K.

`SearchEvidenceRequest.Strategy` defaults to `auto-v1`. Auto selects
`hybrid-rrf-v1` only when no active vector generation exists and no vector
generation is pinned in the request. Otherwise it selects `dense-only-v1`.
The vector generation is resolved once and retained for that query; a missing
pinned generation, generation read error, incompatible embedder, provider failure
or empty vector result never switches auto to lexical retrieval.

`dense-only-v1` runs only the vector route, preserving its rank order
and using the same current-source filter and output limits. Exact and lexical
are reported as `disabled` / `not_selected_by_strategy`; even their generation
IDs are not resolved. Vector failure or unavailability has no lexical fallback,
and an empty unavailable route reports `route_unavailable`, not a successful
absence search. Unknown strategies fail before route/provider calls. The
concrete strategy is recorded in coverage and included in snapshot identity.
Empty/auto and the corresponding explicit concrete strategy share that identity.

`rerank-v1` and `dense-rerank-v1` are explicit opt-ins. The former unions dense
top-K and lexical top-K; the latter never resolves or queries lexical. Both
disable exact. `SearchProfile` pins K, the maximum unique spans, and both adapter
profiles; its ID is included in the snapshot. Candidate spans are deduplicated
without RRF selection and sorted by canonical span key before the model call.
Only current, authorized canonical bytes may be submitted; prepared spans are
filtered once more immediately before the call, and submitted spans again
before emission. Score order is descending, ties by span key. All mandatory
routes must succeed; missing configuration yields `route_unavailable`, while
provider/protocol failure yields `route_failed`, both with empty hits. There is
no refill, score threshold, partial success or implicit fallback. Ordinary
candidate exhaustion is reported as a bounded slice, not a route error.
Coverage separates pre-call drops from post-call filtering and retains provider
usage on failure/cancellation. `DroppedStale` also covers a prepared span
invalidated by the pre-call current filter when a fresh public read reports
neither denial nor deletion. Output budget cuts are separate. The optional eval
observer gets only a copied list of submitted refs, after the call and before
the final current filter; it must not reenter the service.

`dense-identifier-priority-v1` keeps dense ranking and may put one verified
identifier span first. With no query identifiers it runs no lexical search and
returns the dense order. Otherwise it queries at most 20 lexical candidates using
only the pinned identifier tokens and checks each exact span through authorized
OpenSpan (at most 20 calls). Every distinct query ID must be present in the same
span; an OR match alone is insufficient. Exhaustion reports `identifier_candidates`
truncation and a partial lexical route. Of the verified candidates it chooses the
best dense rank; candidates outside the dense pool use lexical rank and stable
span-key ties. Only that chosen hit gains lexical provenance, with no added RRF
vote. Final filtering, exact-span deduplication and prefix budgets still apply.
Unavailable or failed vector retrieval has no identifier-only fallback.

This uses the existing classifier unchanged: any digit, underscore, camelCase or
mixed-script token is an identifier. Numbers such as 2024 therefore activate it.
Hyphens and dots split words: INV-2024-0173 contributes 2024 and 0173, while v1.4.2
contributes v1, 4 and 2. This is token conjunction, not equality of a whole compound
identifier or its prefix/adjacency. There is no language heuristic or special
negation rule. It remains explicit opt-in: promoting a distractor can displace
gold evidence at the output cut. Auto never selects identifier-priority.

Defaults: 20 emitted hits and 8192 budget units; maxima: 100 hits and 65536 units;
query at most 4096 UTF-8 bytes. `Tokenizer=utf8-bytes@1` means one byte in the JSON
encoding of each emitted EvidenceHit object per unit. The response envelope and
coverage are excluded; this is not a claim about a particular LLM tokenizer.
The first allowed hit that exceeds the remaining byte budget ends emission,
preserving a prefix of the filtered ranking. Smaller lower ranks do not skip it.
Output contains refs and route provenance, not source quotes or normalized text.
Use the public OpenSpan to open precisely the requested source revision.

Provider/role filters and nonempty continuation are explicitly unsupported in
M0b. Candidate/output exhaustion includes a reason and `m0b_single_page` as the
absence-of-continuation explanation. Hybrid route failure preserves hits from
other routes; rerank requires all selected routes. Empty partial/failed/budget-limited
searches do not claim global absence.
Global corpus/control counters can conservatively mark another space's index as
lagging. Pending document count remains unknown rather than inferred from commit
counts. Exact FTS is live; a source change during a search is reported in coverage.

`embed/fake` is only a deterministic contract adapter. Its results must never be
reported as multilingual semantic retrieval quality. B3 quality evaluation needs
a separately selected real embedding profile and a fixed corpus/chunk manifest.

## Shared chunk manifest

`Engine.Manifest` (`Service.PlanEvidenceIndex`) scans authorized sources without
writing profiles or generations. It returns the `minerva.chunk-manifest/v3`
summary with projection, source/control epoch, chunk count and SHA-256.

The split points are the strings `evt_001` through `evt_fff` in byte order.
Each of the 4096 ranges hashes its typed `ChunkDescriptor` JSON lines in
(event_id, revision, part_index, start, end) order. The root hashes the schema
name and newline, then one JSON line per nonempty range in increasing order
with fields `bucket`, `docs`, `sha256`, then the typed summary JSON line with
SHA256 omitted. Nil projection stemmers encode as `[]`.

A delta reads only the ranges touched since the physical copy's applied cursor.
Range receipts commit with the active pointer. A slot without v3 receipts is
initialized by one full descriptor scan. The owner checks active receipts against
a full descriptor scan once per day. Existing v1/v2 build pins must be replanned.

`BuildRequest.ExpectedManifestSHA256` pins the exact source set, projection and
epoch. Build hashes the documents it writes and compares before publishing;
a mismatch leaves the previous active generation intact. Invalid digest syntax
fails before side effects. An unsuccessful pinned build may already have made
embedding calls; provider work is not rolled back.

`Service.InspectEvidenceChunks` retains the v1 DocumentID-sorted inventory for
explicit G3/LME scope inspection. Its 100,000-descriptor / 64 MiB JSON bounds,
canonical encoding and source identity formula remain unchanged. Build and the
CLI never retain that inventory.

SQLite writer connections use automatic PASSIVE checkpoints at 1,000 WAL pages
and a 64 MiB `journal_size_limit`. This limits the retained WAL after reset;
readers can still pin a larger active WAL. No blocking TRUNCATE runs in the build
path; the FULL synchronous durability policy is unchanged. See the official
[automatic checkpoint](https://www.sqlite.org/pragma.html#pragma_wal_autocheckpoint)
and [journal size limit](https://www.sqlite.org/pragma.html#pragma_journal_size_limit)
documentation.
