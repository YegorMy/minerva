# Synthetic source and M0b retrieval evaluation

All conversations, identities and strings here are invented. No private export
was used. This is a development fixture, not a holdout or a multilingual quality
benchmark. Every related case has `split: dev`; the loader rejects a family split
across development, validation and holdout.

From the `minerva` module:

```sh
go run ./cmd/minerva-lab eval --help
go run ./cmd/minerva-lab eval --suite testdata/eval/m0a/manifest.json --output /tmp/minerva-m0a-run
go run ./cmd/minerva-lab eval --suite testdata/eval/m0a/manifest.json --profile B1 --output /tmp/minerva-b1-run
go run ./cmd/minerva-lab eval --suite testdata/eval/m0a/manifest.json --profile B3-contract --output /tmp/minerva-b3-contract-run
```

The output directory must be new and its parent must exist. Supply `--revision`
when running with `go run` if build VCS metadata is unavailable. An explicit
revision is caller supplied, not independently verified. `--silent` suppresses
progress on stderr. Stdout contains one JSON summary; the directory contains
`manifest.json`, `cases.jsonl` and `report.md`. Errors or incomplete contract checks
exit nonzero. A measured B0/B1 miss exits zero if the contracts complete.

The manifest pins the four corpus files by SHA-256. The runner records the exact
manifest and case-file hashes too. Only corpus bytes are copied into temporary
`conversations.json` files and imported. Gold, queries and support sets in
`cases.json` are never imported. Each case owns fresh stores; only steps within
one lifecycle case share state. Stores are closed and removed after the case.
The runner accepts no existing database path, calls no model and makes no network
requests. Synthetic labeling is an assertion by the fixture author, not a private
data detector.

| Case family | Checks |
|---|---|
| F07 | Three events, null root skipped, sibling parents retained, selected or unknown leaf, conversation/root contexts |
| F08 | Exact UTF-8 bytes in the second part, emoji, decomposed accent and CRLF; changed import and restart preserve old occurrence/revision; empty and revision-zero spans rejected |
| F10 | A searchable source is backed up, deleted, rebuilt, reimported, reopened, then restored using the current deletion journal; old source/span stays unavailable |
| F12 | Same logical IDs in separate instances retain their own text and search results; deleting in one does not delete in the other |
| B0 | Literal Russian, English and identifier queries; morphology/cross-language misses; a known-absent query |

`base.json` has two text parts in user event `u1`. Gold is authored against the
second part: `Эхо: память 🦉 é\r\nконец` (the file contains actual decoded CRLF).
UTF-8 half-open offsets `[8,25)` select `память 🦉`; `[26,41)` select the decomposed
accent through `конец`. These offsets and strings are not computed by Minerva's
span helper. `revised.json` changes that source; `unknown.json` omits current_node;
`foreign.json` places a unique search token in an independent instance.

B0/B1 queries require one sufficient support set. Hit means at least one gold source
was returned; complete support means every source in at least one alternative set
was returned at the exact revision. Missing gold is an execution error, not a
retrieval miss. Absence requires an untruncated, explicitly empty searched scope.
Returned order, refs, route and truncation are recorded without source quotes.

Expected current B0 result: 3/5 positive-query hits and complete supports, 1/1
correct absence. Literal FTS cannot match Russian inflection `памятях` or English
`dark theme` to the Russian source. Those are measured limitations. They must not
be advertised as semantic recall success. There is no token-matched comparison,
answer model, ranking-quality claim, large-export benchmark, memory/graph eval or
Runner test here. Latency includes temporary import; token usage, RSS and index
size are unmeasured. Independent holdout and semantic B3–B5 comparisons remain separate.

## M0b profiles on the same pinned corpus

The default profile remains B0. B1 builds the pinned normalized lexical index
and searches through public `Service.BuildEvidenceIndex` / `SearchEvidence`.
Literal FTS and normalized lexical candidates are fused. Expected development
fixture result is 4/5 positive source hits and complete supports, 1/1 correct
absence: `памятях` matches `памяти` in the original source. English `dark theme`
still misses the Russian text. The stemmer does not conflate every inflection
(`память` and `памяти` differ); no dictionary tailored to these cases is added.
The unchanged `B0-*` case IDs identify the shared baseline queries, not the
selected run profile.

B3-contract builds both lexical and vector indexes using `embed/fake`. It tests
routing, exact current spans, budgets and lifecycle only. Hit, complete-support
and correct-absence metrics are all null: fake KNN results are not semantic
quality measurements. A vector route can return unrelated candidates even for
the known-absent query. In instance-isolation tests, all returned vector spans
are opened and checked against that instance's canonical bytes; the literal
absence oracle applies only to exact/lexical routes.

Each indexed search records its exact spans, ranks, route provenance, coverage,
generation/profile IDs and watermarks, plus actual output counts. The 8192-unit
budget uses `utf8-bytes@1`: serialized EvidenceHit JSON bytes, excluding the
response envelope. A one-unit probe with known hits must report budget exhaustion,
not absence. Generation manifests record build counts; pending counts and provider
usage remain unknown when the API does not measure them. The lifecycle case
builds indexes before backup, deletes, rebuilds empty generations, reopens and
restores with the deletion journal; the old vectors must not revive.

B0 limits events; indexed profiles limit spans. Support metrics deduplicate to
exact event revisions, so overlapping chunks never become independent support.
These are not token-matched rankings or answer-quality comparisons. A real B3
evaluation still requires an explicitly selected embedding provider and a complete
shared chunk manifest; this report records returned spans only. No real provider,
private corpus or automatic download is selected by this runner.
