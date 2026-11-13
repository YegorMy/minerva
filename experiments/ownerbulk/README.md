# Owner bulk Batch queue

One-off local driver over the native Batch CLI. Each corpus has one driver and
the existing `writer.mutex`/`pause` protocol. Native storage owns admission,
reserves, unknown outcomes, accounting and apply; this script never edits them.

`corpus-driver.sh` keeps the current **$40** native ledger cap. It submits the next
shard without waiting for the preceding one, then polls the corpus queue and
collects terminal shards. On `budget_exhausted`, it collects ready shards before
trying preparation again. Other corpora may also free the shared ledger reserve.
It drains every pending shard, including a pilot bypassed by an approved sync
probe, before setting the corpus completion marker. That marker means the driver
finished; native reports still describe validation failures and coverage holes.
Native `no_work` ends submission only when the same job's status reports zero
`not_started` windows, then drains pending batches. Lease errors and `no_work`
with remaining windows stop immediately; they never wait for a budget release.

The queue is reconstructed from native `STATE.json` files on restart. An existing
remote ID is reused; an uncertain submission with no remote ID stops for native
reconciliation. Only typed `batch_fetch_retryable` fetch failures retry, with the
same bounded backoff as the earlier driver. No paid generation is repeated.

## Switching a corpus

Run from the Aluna workspace root, in the operator's interactive shell containing
the configured API environment. Stop the previous driver for this same corpus at
an idle boundary first. V3 also takes `controller-PROVIDER.mutex` for its lifetime and refuses a second
v3 controller. It never takes over an existing lock; inspect a stopped process
before manually clearing a stale lock. V2 does not participate in this guard,
so the initial operator handover is still required. Do not run two drivers over
the same shard directories or
replace executables pinned in an existing process. Keep other active drivers and
their pinned binaries intact. No source, receipt or ledger files need rewriting.

For docs, after reviewing its sync probe and explicitly approving the gate:

```sh
BM=$PWD/.hive-workspace/big-memory
W=$PWD/.hive-workspace/big-memory-probe/20261113-hivedocs-sync10-sol
DRIVER=$PWD/minerva/experiments/ownerbulk/corpus-driver.sh
zsh "$DRIVER" --dry-run hivedocs hivedocs hivedocs.done hivedocs-001 "$W"
MINERVA_BATCH_BIN="$BM/bin/minerva-fetch" \
  zsh "$DRIVER" hivedocs hivedocs hivedocs.done hivedocs-001 "$W"
```

For Codex, first finish the native Batch performance fix, prepare its pilot, and
review a separate sync10 probe pinned to that pilot. Then use the same invocation
with provider `codex`, origin `mac`, ready flag `codex.done`, pilot `codex-001` and
its own approved workspace. Set `MINERVA_BATCH_BIN` to the architect's reviewed
new native executable. If a plan must be built through the new laboratory binary,
also set `MINERVA_PLAN_BIN=/abs/minerva-lab-SHA` and `MINERVA_PLAN_MODE=lab`.

`--dry-run` reads the native ledger, local queue and probe identity without
credentials, API calls, canonical writes or new funding allocation. The optional final probe argument is explicit operator approval. Without it the
original remote pilot must complete and pass its existing technical gate.
`BIG_MEMORY_DIR` overrides the private root; defaults and retry intervals are
documented by `--help` and `-h`. Stdout is reserved for CLI metadata; progress and
native JSON/errors remain in the private run directory.

## Probe metadata

Native probe reports contain private text. The summarizer reads them as data and
prints only counts. Select the judge version explicitly:

```sh
python3 minerva/experiments/ownerbulk/probe_summary.py "$W" --judge-dir judges/v2
```

It writes private `SUMMARY.json` and `profile.json` for the existing
`approved-probe-gate.py`. It reports invalid judge windows separately; time, role,
atomicity and usefulness flags overlap verdicts and never inflate their
denominator. `semantic_gate_pass` reflects the agreed >=9/10 valid windows,
>=90% supported verdicts and no unsupported/contradicted verdicts. The script
does not approve anything. An operator may explicitly accept incomplete judge
coverage under the owner's decision; the summary keeps that coverage visible.
Money remains authoritative in the native probe/funding journals, not this
metadata summary.

Final aggregate settlement/indexing remains the existing architect handover.
Do not raise only the script's number to $80: both the native ledger/jobs and
the funding allocation currently pin $40. Raising those caps is a separate
reviewed change; outstanding reserves must not be reset or counted twice.

## Local proof

```sh
zsh -n minerva/experiments/ownerbulk/corpus-driver.sh
python3 -m unittest discover -s minerva/experiments/ownerbulk -p 'test_*.py' -v
```

The tests use a fake CLI and temporary metadata only. They verify overlapping
submissions, collection before retrying a full budget, restart without duplicate
submission, typed fetch retry, refusal of unknown submissions, side-effect-free
help, and honest partial judge coverage. No model, private corpus or real ledger
is used.
