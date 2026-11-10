package main

const rootHelp = `minerva-g3 - G3 cal answer harness, slice 1: index, retrieve, preflight, plan.

Usage:
  minerva-g3 index     --root DIR --split S --freeze-sha SHA --store DIR --space ID --cell CELL
                       --embedding FILE --reranker FILE [--extraction FILE] --out FILE [--quiet]
  minerva-g3 retrieve  (same flags as index, minus --out/--extraction) --identity FILE --run DIR
  minerva-g3 preflight --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...]
  minerva-g3 plan      (same as preflight) --out FILE
  minerva-g3 --help | -h        print this help (every command also accepts --help and -h)

CELL is raw, memory:terra, memory:luna, hybrid:terra or hybrid:luna. Retrieval uses only the
product APIs (SearchEvidence, Recall, Evidence, OpenSpan) under the frozen H1 policy; there is
no answer, judge or compare command in this slice.

Privacy: commands print counts, hashes and codes on stdout (JSON) and progress on stderr; they
never print questions, gold, categories or conversation text. Embedding and reranker settings
must name a loopback endpoint; hosted endpoints are refused. Nothing contacts a model.
Unknown flags and positional arguments are errors and nothing is read or written before they
are rejected.

Exit status: 0 on success, 1 on any error (including retrieval failures).
`

const indexHelp = `minerva-g3 index - verify a store against the frozen split scope and build its indexes.

Usage:
  minerva-g3 index --root DIR --split cal|eval --freeze-sha SHA --store DIR --space ID --cell CELL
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
  minerva-g3 index --root ./g3 --split cal --freeze-sha "$SHA" --store ./stores/raw --space g3 \
    --cell raw --embedding emb.json --reranker rr.json --out ./out/raw.identity.json
Privacy: no question or conversation text is printed. The store is modified (index generations
are added); the identity file is sealed.
`

const retrieveHelp = `minerva-g3 retrieve - run the frozen H1 retrieval for every question of the split and save the results.

Usage:
  minerva-g3 retrieve --root DIR --split S --freeze-sha SHA --store DIR --space ID --cell CELL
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
  minerva-g3 retrieve --root ./g3 --split cal --freeze-sha "$SHA" --store ./stores/raw --space g3 \
    --cell raw --embedding emb.json --reranker rr.json --identity ./out/raw.identity.json --run ./run
Privacy: payloads and citation maps stay in the private run directory; stdout has counts only.
`

const preflightHelp = `minerva-g3 preflight - check the suite and the store identities of all cells; writes nothing.

Usage:
  minerva-g3 preflight --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...]

Flags:
  --root, --split, --freeze-sha   as in index
  --identity LIST                 comma-separated identity files from index (required)

Checks: the frozen chain and denominator, every identity's split and scope against the suite
pin, distinct valid cells, and one shared corpus (equal logical source identity) across raw,
Terra and Luna stores.
Output (stdout, JSON): suite pin hashes, number of cells, tasks (denominator x cells), policy id
and the per-cell store ids. It writes nothing and opens no store.
Example:
  minerva-g3 preflight --root ./g3 --split cal --freeze-sha "$SHA" --identity a.json,b.json
`

const planHelp = `minerva-g3 plan - preflight, then seal the retrieval plan.

Usage:
  minerva-g3 plan --root DIR --split S --freeze-sha SHA --identity FILE[,FILE...] --out FILE

Flags:
  --root, --split, --freeze-sha, --identity   as in preflight
  --out FILE    plan file to create (required); mode 0444, written atomically, never overwritten

The plan lists every task (cell x question, opaque ids only) with the suite pin, the policy id
and the per-cell store ids. It carries no query, category or gold.
Output (stdout, JSON): the same summary as preflight plus the plan file hash.
Example:
  minerva-g3 plan --root ./g3 --split cal --freeze-sha "$SHA" --identity a.json,b.json --out ./out/PLAN-RETRIEVAL.json
`
