# M0b evidence retrieval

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
bytes per window and 10000 chunks per event. Source scan is 32 events/4 MiB per
batch. Oversized sources or excessive chunk counts fail the generation, retaining
the previous active index. No hidden skipped-source completeness claim is made.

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

The builder checks both watermarks on every source page and seals only after EOF.
Storage performs the final CAS against those watermarks and the caller's
ExpectedActive. On failure/cancellation it attempts a bounded failure-marker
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

`Engine.Manifest` (public wrapper `Service.PlanEvidenceIndex`) performs a complete
owner-authorized scan without registering profiles or creating generations. It
uses the same projector as Build, checks every source epoch and rechecks the
watermarks after EOF. The result contains a full projection profile and sorted
chunk descriptors with exact spans and source/lexical hashes; it contains no text.
The shared model helper fixes its canonical encoding and SHA-256.

`BuildRequest.ExpectedManifestSHA256`, when nonempty, pins that exact source set,
projection and epoch. Build computes the manifest from the documents it actually
writes, compares before publishing, and retains the old active generation on
mismatch. Invalid digest syntax fails before side effects. Manifest planning and
pinned builds cap descriptors at 100,000 entries and 64 MiB of summed descriptor
JSON bytes; they fail rather than skip excess entries. Ordinary unpinned M0b
builds retain their existing limits. A failed pinned build may already have made
embedding calls; provider work is not rolled back.
