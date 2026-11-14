# Owner bulk Batch queue

The funding commands below document the allocation-era A/B run. Keep it on its
pinned `minerva-lab-5349c49` and matching native executable. The current lab uses
`rundb-local-budget/1`: `owner funding` is removed, native stores enforce their
own caps, and reports only read totals. Do not rebuild binaries for the archived
run or point a new financial protocol at its run directories.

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
Native `no_work` ends submission only when the same job's queue reports zero
`eligible_windows`, then drains pending batches. Lease errors and `no_work`
with remaining windows stop immediately; they never wait for a budget release.

Queue/budget checks use `minerva extract queue`, which reads metadata in one
snapshot without source validation, captures or mapping bodies. Its
`eligible_windows` is a dispatch candidate count, not a quality or coverage verdict.
Full `extract status` reports remain at pilot gates and final completion.
The native executable must support `extract queue`; the driver checks its
side-effect-free help before taking locks or submitting paid work. Use a reviewed
matching native build for a new controller; keep existing running pins intact.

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
MINERVA_BATCH_BIN=/abs/reviewed/minerva-with-queue \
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

## Additional $40 without changing sent jobs

After explicit owner approval, `--topup` uses a second native ledger
`big-p2-night-b` capped at $40. Ledger A and all sent job budgets stay at $40.
Together their maximum exposure is $80. The original scope/config is reused:
native Prepare skips work with any existing attempt or selected result, including
queued and unknown A attempts. An unused capture alone may be reused on B.

The operator first stops the previous controller for this corpus at an idle
boundary and verifies its exit and released locks. Then one controller handles
both queues; it collects each shard under the JobID from its own PLAN.json.
It prepares only new `PROVIDER-b-NNN` directories, requires the original approved
probe, and writes `PROVIDER-b.p2done` after draining A and B. No pilot is sent
again. Other corpora may continue using ledger A.

For that archived run, use its pinned laboratory executable. Before starting B:

```sh
LAB=/abs/pinned/minerva-lab-5349c49
"$LAB" owner funding --phase allocate --data "$BM/store-big" --space owner \
  --stage p2-night-b --cap-usd 40 --product-ledger big-p2-night-b \
  --ledger "$BM/ledger.jsonl" --run-dir "$BM/funding/p2-night-b"
zsh "$DRIVER" --dry-run --topup hivedocs hivedocs hivedocs.done hivedocs-001 "$W"
MINERVA_BATCH_BIN=/abs/reviewed/minerva \
  zsh "$DRIVER" --topup hivedocs hivedocs hivedocs.done hivedocs-001 "$W"
```

Use a reviewed native build with `extract queue`, Batch source reuse and offline
lease fixes. Keep old executables pinned in other processes.

The B funding selector is frozen in run.db; B must have zero exposure when
allocated. The old A allocation can select its own product ledger only if its
original baseline was zero. After both queues finish, settle them separately
with the same new funding executable (never use the old whole-space settlement):

```sh
"$LAB" owner funding --phase settle --data "$BM/store-big" --space owner \
  --stage p2-night --product-ledger big-p2-night \
  --ledger "$BM/ledger.jsonl" --run-dir "$BM/funding/p2-night"
"$LAB" owner funding --phase settle --data "$BM/store-big" --space owner \
  --stage p2-night-b --product-ledger big-p2-night-b \
  --ledger "$BM/ledger.jsonl" --run-dir "$BM/funding/p2-night-b"
```

Rollback stops new B submissions and drains sent B shards before settlement.
An allocation cancelled before the first B job can settle as zero because its
frozen ledger does not exist. No A receipt, budget or funding identity is rewritten.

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
