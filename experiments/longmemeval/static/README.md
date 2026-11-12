# LME static adapter

`Policy(Raw|Hybrid, contextCap)` defines raw or c20_evraw on existing H1 retrieval:
20 belief refs, 40 evidence items/ref, 64 KiB/ref, pack evidence then raw; belief text
is not delivered. The context cap and live choice of hybrid await the owner.

Create one `rundb` for the experiment. `EnsureRun` and lease one immutable budget scope
per cell, with the cap/calls for **all cases**, then call `RunCell` with its `armdb.Config`.
Each `Case` contains a public `QuestionRow`, `store.StoreBinding`, and built index identity.
Raw's binding has no extraction pin; hybrid's is Luna. The same per-case store can supply
both. `RunCell` opens each store through `store.Open`, seals all parents before work,
and finalizes outcomes through the shared executor/bridge. It returns the scheduled list
even on an execution error; retain that list for scoring and resume with unchanged pins.

Requests add LME `FramingText` and explicit `query_now` to the common G3 answer envelope.
Full-input admission leaves G3's 4 KiB framing allowance before reserve. The six bytes
used to journal a static pack are counted by Arm, then removed before model delivery.

On the evaluator side, `PrepareJudges` joins `armdb.Export` to that scheduled list and
uses the existing LME judge rubrics. Only final answers produce a request; missing,
unknown, failed and budget-blocked parents count zero in correct/all-scheduled and keep
their reason. Keep the seed stable for blind IDs. This is judge request preparation,
not another paid execution loop. Gold/types never enter `RunCell`.

P2 extraction remains under its existing per-store JobSpec budget/ledger. A global
extraction allocation is required before live orchestration. This package adds neither
a live launcher nor a new ledger mechanism; tests use SQLite and fake backends only.
