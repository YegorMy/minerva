# Open RU/EN retrieval development set

These 48 source events and 48 queries are hand-authored fiction. There are eight
semantic families, each with one main source and five nearby distractors. Four
main sources are Russian and four English. Each family has five supported
queries and one absent-support probe. Cross-language directions, inflection,
paraphrase, negation and exact identifiers are represented. All cases are `dev`.
This is not the separately authored closed holdout and cannot establish a winner.

Only `corpus.json` is imported. `cases.json` supplies queries, categories and
independent source-ID support sets; none of that gold is indexed. Manifest SHA-256
pins the corpus bytes. Each event is short enough to fit in the shared default
1024-byte window. The complete chunk manifest must still be captured and checked
by every indexed profile: do not infer equal chunks merely from document counts.
The five-item result cap makes the 48-event corpus larger than the candidate page.

Positive metrics concern finding the exact source revision containing the needed
facts. They do not test whether an answering model interprets negation, combines
facts, or gives a correct answer. No answering model is used. Absent-support
probes ask about an unrecorded detail, sometimes in an otherwise relevant source;
returning related material is not proof that this detail was recorded. Dense KNN
has no calibrated abstention threshold in this experiment. Record its candidates
without claiming answerability or tuning a threshold on these cases.

Paired B1, B3-bge and B3-voyage runs must use identical source/projection/chunk
identities, RRF and output budgets. A profile failure remains in the denominator;
never compare only the successful subset. Report cases and semantic families,
not 48 independent samples. Do not alter these fixtures after inspecting a model
comparison and continue to call them the same experiment.

All names and identifiers, including TEST_TOKEN_42, are synthetic labels, not
credentials. Hosted-provider authorization for this fixture does not authorize
sending a private archive. A real archive/subset needs the owner's explicit
selection; this runner never accepts a database to reuse.


Gold revision v2 adds exact support spans to the unchanged source identities.
Corpus bytes, query wording and semantic support choices are unchanged from v1.
Each positive dev case pins the whole short target part with independently authored
UTF-8 bounds and text. Shared retrieval requires exact-span gold: finding another
chunk of the same event is insufficient. Coverage may join overlapping returned
ranges of the same part and exact revision; gaps, other parts and older revisions
never cover the expected support. This correction precedes real-model runs.

## Running the comparison

From the `minerva` module, use new output paths (parents must exist):

```sh
go run ./cmd/minerva-lab eval --retrieval --profile B1 --suite testdata/eval/m0c/manifest.json --output /tmp/minerva-m0c-b1
go run ./cmd/minerva-lab eval --retrieval --profile B3-bge --suite testdata/eval/m0c/manifest.json --embedding-config testdata/eval/m0c/bge.omlx.example.json --chunks /tmp/minerva-m0c-b1/indexes.json --output /tmp/minerva-m0c-bge
go run ./cmd/minerva-lab eval --retrieval --profile B3-voyage --suite testdata/eval/m0c/manifest.json --embedding-config testdata/eval/m0c/voyage.example.json --chunks /tmp/minerva-m0c-b1/indexes.json --output /tmp/minerva-m0c-voyage
```

The BGE example pins the lab's oMLX 0.7.2 FP16 checkpoint and loopback endpoint;
it does not download a model or start a server. Check these public metadata
against the selected local installation before using the example elsewhere.
The Voyage example names an environment variable, never its value. Populate it
through the owner's normal secret setup; do not put the value in this file or
command history. That command sends only this synthetic corpus and its queries
to the official Voyage endpoint. There is no automatic fallback between profiles.

`--retrieval` builds each corpus once, saves complete chunk manifests in
`indexes.json`, and pins generation IDs for every query. Real profiles require
matching baseline manifests before any embedding request. Model metadata is
caller-supplied; HTTP responses naming a different model are rejected, but the
runner does not attest remote weights. The hosted profile is upstream-unpinned.
An old manifest from different source bytes, revision, projection or watermark
fails rather than silently rebuilding a different experiment.

Reports distinguish index duration/usage from per-query duration/usage. Query
latency includes checking returned source bytes through the public API; it is not
isolated neural inference time. Calls count HTTP attempts, including retries;
unknown token consumption stays null. No price/cost or peak-RSS estimate is
invented. The budget is ref-object JSON bytes, not LLM context tokens or quotes.
Gold text never appears in report artifacts. Full-span support and partial
coverage are separate, and failed/unrun cases remain in the positive denominator.

## Matched dense-only diagnostic

Shared retrieval accepts `--strategy hybrid-rrf-v1` (the default) or
`--strategy dense-only-v1`. For example, from the module, with a new output path:

```sh
go run ./cmd/minerva-lab eval --retrieval --profile B3-bge --strategy dense-only-v1 --suite testdata/eval/m0c/manifest.json --embedding-config testdata/eval/m0c/bge.omlx.example.json --chunks /tmp/minerva-m0c-b1/indexes.json --output /tmp/minerva-m0c-bge-dense
```

The evaluator pins `hybrid-rrf-v1` when no strategy is supplied, for both lexical
and vector profiles (including lifecycle contract checks). Unlike the search API,
it refuses `auto-v1` before input/config reads or index/provider work. Experiments
therefore cannot change their retrieval policy when an index becomes available.

The same option applies to B3-voyage and the unscored B3-contract. B1 refuses
dense-only because it has no vector profile. Query strategy is separate from
the embedding/index profiles and full chunk digest. B3 still builds both indexes
for comparable build accounting, but dense-only does not query or resolve exact
and lexical routes. Results retain vector ranks, current-source filtering and
the identical ref-object-byte budget. A vector failure/unavailable route fails
the quality case without a lexical fallback or a measured quality miss.

The effective strategy appears in the manifest, Markdown, per-query coverage and
snapshot identity. Compare runs at the same code revision and manifest digests;
an external event-level probe with a different chunker is not this measurement.
Use a fresh output directory for every run; do not overwrite the frozen hybrid
results or tune a new policy on an already inspected holdout.

## Identifier-priority candidate and diagnostics

Use `--strategy dense-identifier-priority-v1` with B3-bge, B3-voyage or the
unscored B3-contract. It promotes at most one span after checking every distinct
query identifier token through OpenSpan. Lexical candidates and source proofs
are capped at 20 and truncation is reported. Numeric tokens qualify; hyphenated
or dotted IDs are split by the existing tokenizer, so matching all identifier
tokens does not guarantee a compound's prefix, spelling or adjacency.

```sh
go run ./cmd/minerva-lab eval --retrieval --profile B3-bge --strategy dense-identifier-priority-v1 --suite testdata/eval/m0c/manifest.json --embedding-config testdata/eval/m0c/bge.omlx.example.json --chunks /tmp/minerva-m0c-b1/indexes.json --output /tmp/minerva-m0c-bge-id-priority
```

Each case also records a dense-only reference against the same generation IDs
and the exact same query vector. A case-local eval memo avoids a second provider
call, resets between cases and never caches document embeddings. This diagnostic
does not change the production embedder. The reference's full evidence and
separate elapsed time, plus total diagnostic time, are recorded in cases.jsonl;
primary query latency excludes that diagnostic work. Provider usage counts all
actual attempts, including retries, without charging a replay as another call.

Per-case and per-category tables show rule eligibility, an emitted priority span,
whether it moved the first rank, whether it fully covers any gold support and
whether complete support was lost compared with the same-vector dense reference.
An already top-ranked qualifying span counts as applied but not moved. No emitted
priority span means applied=false, even if a candidate was filtered or did not fit
the output budget. Absence and fake-vector semantic fields stay unmeasured.
Failed references remain incomplete cases; they are not dropped from totals.

## Evidence behind the API default

The independently authored second synthetic RU/EN holdout was frozen before
running the concrete strategies at `5416bd3`: 190 events, 202 canonical chunks,
50 positive-support queries and 10 absent-support probes. All runs used the
same inputs, chunk manifest and output budgets. Complete span support was:

| Strategy/profile | Positive support | Cross-language subset |
| --- | ---: | ---: |
| B1 lexical | 22/50 | 0/20 |
| BGE-M3 hybrid | 30/50 | 3/20 |
| BGE-M3 dense-only | 45/50 | 18/20 |
| BGE-M3 identifier-priority | 45/50 | 18/20 |
| Voyage-4 hybrid | 32/50 | 4/20 |
| Voyage-4 dense-only | 49/50 | 20/20 |
| Voyage-4 identifier-priority | 49/50 | 20/20 |

BGE dense gained 17 queries and lost two relative to hybrid (one identifier query
and one paraphrase). These results support selecting dense-only for the API when
a vector generation exists; they do not establish that it wins every query.
Identifier-priority was eligible on zero of the 60 queries, so this holdout did
not test its promotion path. A controlled integration test demonstrates that
promotion can displace gold at the output limit. The rule therefore stays opt-in
pending a new independently frozen eligible-ID set. Absent probes are not scored
as correct absence, and fake embeddings are never semantic-quality evidence.

Raw run bundles live in the workspace notes under
`minerva-m0c-holdout2-{b1,bge-hybrid-rrf-v1,bge-dense-only-v1,bge-dense-identifier-priority-v1}-5416bd3`;
`RFC-012-holdout2-review-sol.md` records the BGE review and input commitments.
Voyage bundles use `minerva-m0c-holdout2-voyage-{hybrid-rrf-v1,dense-only-v1,dense-identifier-priority-v1}-5416bd3`;
`RFC-012-voyage-review-sol.md` records the independent paired-provider review.

Voyage dense gained five queries and lost one versus BGE dense: +4/50, or eight
percentage points. The case-level two-sided exact sign test is 0.21875 (5:1
discordant cases); the small, topic-clustered set does not establish general
provider superiority or equivalence. On the 40-positive open dev set both
providers score 39/40 hybrid and 40/40 dense/idprio. Voyage dense gained 18 and
lost one against its own hybrid on holdout-2.

Holdout-2 dense query median/p95 were 29.411/37.682 ms for local BGE and
290.849/721.558 ms for hosted Voyage (60 queries, p95 nearest rank, including
source-byte checks, excluding builds). These are single-run observations, not
controlled repeated latency benchmarks. Index plus query usage was 64 calls /
13275 input tokens for BGE and 62 / 14126 for Voyage; different tokenizers and
unmeasured local/hosted costs prevent treating this as a monetary comparison.

Both providers had zero eligible identifier-priority queries on holdout-2.
Voyage idprio matches its same-vector dense reference in all 60 cases, but the
independently embedded dense and idprio runs differ at rank five on one absence
probe, with no quality-score change. Identical scores do not imply identical
results across separate provider calls.

Voyage was measured on the same exposed frozen dataset after BGE, not on a new
blind holdout. The exposed holdout is not a tuning set. Only synthetic text was
sent to Voyage; private inputs require a separately selected scope. Dense-only
remains the vector API default; these results do not declare a provider winner.
