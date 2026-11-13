# Owner ChatGPT pilot → full ingestion

One-off funding bridge over the existing Driver/Executor. One stable plan, run
directory, $5 allocation, and product-store ledger cover both phases. The existing
`lme-openai` ceiling remains $60. `run.db` binds the allocation; attempts and their
money remain exclusively in the product store. No E1 ledger, answerer, summary,
embedding or index work is performed.

From the Minerva module directory:

```sh
go build -o /private/tmp/minerva-owner-ingest ./cmd/minerva-owner-ingest
owner_ingest() {
  /private/tmp/minerva-owner-ingest \
    --plan-dir ../.hive-workspace/owner-bench/dry-run-v1 \
    --run-dir ../.hive-workspace/owner-bench/ingest \
    --lme-ledger ../.hive-workspace/lme-openai/ledger.jsonl \
    --price-table ../.hive-workspace/lme-m4b-dev/luna-price.json "$@"
}
owner_ingest --phase prepare
# Architect only, after the owner's GO for each paid phase:
owner_ingest --phase pilot --allow-hosted
owner_ingest --phase full --allow-hosted
# After reviewing the final result (or explicitly abandoning the run):
owner_ingest --phase settle
```

`prepare` is the default: validates pins/current source hashes and prints metadata,
with no writes, credentials or allocation. It reads the saved
`sol-owner-pilot-scope.txt`: unique whole conversations totaling10..20 windows
(the approved owner scope has16). Both paid phases run K16 with serial apply.
`--help`/`-h` are side-effect-free. Errors and reports contain no source/model text.
JSON stdout and saved metadata contain private IDs; files0600/directory0700.

Paid phases seal/verify funding before admission and persist JobIDs before calls.
Repeat the same phase and paths after interruption. Full reuses pilot installations;
accepted results are not generated again, unknowns are not retried. Per-call timeout
is10minutes. Cancellation joins dispatched calls and saves a report. Holes produce
nonzero exit after reporting; inspect them before deciding to run full. Full requires
a saved pilot report. Allocation stays open between phases and after failure.

`settle` makes no model calls. Under the store writer lock it recovers expired
intents, reads ONE common ledger total, and durably saves `SETTLEMENT.json` before
the aggregate append. Known spend + unknown reserve + open reserve stays charged;
only the unused cap is released. Repeating settlement reuses that snapshot exactly,
including after a failed append/lost acknowledgement. Saved or aggregate settlement
blocks further paid phases. There are no duplicated per-attempt run.db charges.
