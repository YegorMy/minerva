# Shared evaluation base

`ident`, `rundb` and `attempt` are the compatible base extracted from G3. G3's old
`ident` and `rundb` import paths remain aliases and forwarding functions over the
same implementation. No database migration or frozen identity change is required.

Dependencies point down: a benchmark or Arm executor uses `attempt`, which uses
`rundb` and `ident`. Production base code never imports G3, Arm, or provider configuration.
Cross-path compatibility tests deliberately import the old G3 facades; `_test.go`
files are exempt from this production dependency guard.
The existing bounded filesystem/JSON helpers still come from `e1/artifact`; their
separate migration must preserve their byte and path semantics.

`attempt.RunTask` runs a prepared task and its technical retries. It does not list
tasks, schedule model/tool decisions, acquire leases or recover a crashed batch.
The caller can register a new task immediately before calling it, and must verify
the actual request fingerprint against the registered task. `rundb.Admit` records
the supplied fingerprint; legacy admission does not perform this comparison.

Adapters retain their own output classifier, retry whitelist, limits and backoff.
The driver binds each result to its admission, usage and completion time. Unknown,
accepted and cancelled outcomes do not retry. `CaptureBackend` lets a judge inspect
a bounded raw completion after schema rejection; it does not decide whether that
completion is an acceptable verdict. G3's parser and salvage rules remain in G3.

The database retains the existing funding policies (`g3-openai` / `anthropic`),
allocation hash domains, identity JSON and ledger formats. These are legacy
compatibility policies, not defaults for a new benchmark. A new funding policy or
parent/child task schema requires its own reviewed change. Calls caps are supplied
by callers, not calculated from a G3-specific task formula here.

Extensions use `rundb.DB.WithTx` for opt-in table creation and atomic writes under
the existing process lease. One operator owns the run; there are no extra writer
tokens or takeover protocol. Exports use `OpenReadOnly` with `WithTx` for a snapshot.
Callbacks do not call DB methods or perform model/tool I/O inside the transaction.

Synthetic compatibility fixtures were frozen on `8d5fdeb`, before the source move:

- `g3/answer/testdata/evalkit-plan.json`: exact plan bytes and identity.
- `g3/answer/testdata/evalkit-read.json`: selected answers, status and snapshot.
- `g3/rundb/testdata/evalkit-8d5fdeb.sql`: accepted, unknown, running, closed and
  Anthropic identity rows, for old-database reads, recovery and settlement.

These fixtures are not regenerated to accommodate a refactor. Existing G3 tests
continue to exercise old imports, and evalkit tests cover cross-import database
compatibility, dependency direction, dynamic tasks, fault boundaries and retries.
