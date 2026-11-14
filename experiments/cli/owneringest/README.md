# Owner ChatGPT pilot → full ingestion

One-off launcher over the existing Driver/Executor. One stable plan and native
product-store ledger cover pilot and full under a common $5 cap. Morpheus owns
per-attempt reservations and charges in the same database as the jobs. There is
no external allocation ledger or settlement phase. No answerer, summary,
embedding or index work is performed.

From the Minerva module directory, for a **new** run directory:

```sh
go build -o /private/tmp/minerva-lab ./cmd/minerva-lab
owner_ingest() {
  /private/tmp/minerva-lab owner ingest \
    --plan-dir ../.hive-workspace/owner-bench/dry-run-v1 \
    --run-dir ../.hive-workspace/owner-bench/ingest-local-budget \
    --price-table ../.hive-workspace/lme-m4b-dev/luna-price.json "$@"
}
owner_ingest --phase prepare
# Architect only, after the owner's GO for each paid phase:
owner_ingest --phase pilot --allow-hosted
owner_ingest --phase full --allow-hosted
```

`prepare` is the default: validates pins/current source hashes and prints metadata
without writes or credentials. It reads `sol-owner-pilot-scope.txt`: unique whole
conversations totaling 10..20 windows (the approved owner scope has 16). Both paid
phases run K16 with serial apply. `--help`/`-h` are side-effect-free. Errors and
reports contain no source/model text. Metadata contains private IDs; files are
0600 and directories 0700.

Paid phases pin the plan ID before opening the native store and persist JobIDs
before calls. Repeat the same phase and paths after interruption. Full reuses
pilot installations; accepted results are not generated again, unknowns are not
retried. Per-call timeout is 10 minutes. Cancellation joins dispatched calls and
saves a report. Holes produce a nonzero exit after reporting; inspect them before
running full. Full requires a saved pilot report.

Financial protocol is `rundb-local-budget/1`; independent stores have independent
caps. Old bridge directories containing run.db, ALLOCATION.json or SETTLEMENT.json
are refused before native jobs are written. Finish those archives with their
pinned legacy binary. Rollback keeps each run on its matching binary and never
rewrites old identities or receipts.
