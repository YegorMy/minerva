# Minerva laboratory

`minerva-lab` is the composition root for benchmarks, judges and owner-specific
tools. It calls the same Go APIs, extraction pipeline, runner adapters and storage
as the product. There is no second implementation of memory algorithms.

From the `minerva` module directory:

```sh
make build
./out/minerva --help
./out/minerva-lab --help
./out/minerva-lab owner probe --help
./out/minerva-lab lme dev --help
```

`make build-product` and `make build-lab` build each artifact separately; `OUT`
defaults to `out`. `go run ./cmd/minerva-lab COMMAND ...` also works. Every command
and group accepts `--help` and `-h` without opening a store, reading credentials,
calling a model or writing files. Lab commands retain their existing flags,
output formats, budgets, resume rules and exit statuses. Root dispatch errors
exit 2; a selected command retains its own error policy.

## Command migration

The old `minerva-*` executables are gone: use `minerva-lab eval|e1|g3|lme|owner ...` (add the family or owner verb before the original flags; pinned inputs and saved run artifacts do not change). The belief index builder is now `minerva --data DIR memory index build`.

The generic belief index builder belongs to the product and remains loopback
only. The Hive document importer is an owner one-off. Claude and Codex source
adapters, native extraction (including Batch), memory, recall and evidence APIs
remain product code. Unit/integration `_test.go` files stay beside that code;
they are not linked into either executable.

`experiments/cli` contains Go command handlers; `experiments/retrievaleval`
contains the former root `eval` package. Other experiment packages keep their
existing boundaries and compatibility facades. The compiler dependency test
`TestProductDoesNotImportLaboratory` checks both the public library and product
CLI against transitive imports of `experiments`. Gold/retrieval separation checks
remain in place. The Python [owner benchmark](ownerbench/README.md) is a separate
laboratory tool, invoked explicitly. The Go dispatcher does not launch legacy Go executables.

## Existing runs

Keep a running job on its archived executable and original launcher. Builds go
to `out/` and never overwrite versioned `bin/` files. No store migration is
required. Source revision and executable SHA checks still apply: a new build is
not a substitute for the executable pinned in an existing run. Historical
manifests, designs and fixtures intentionally retain their old command names.
Rollback uses the earlier source revision and pinned executable, not a database
downgrade. No stored schema, ID/hash domain, prompt, model profile or funding
protocol changes as part of this split.

For a new run, use the new entry point, then follow that experiment's own
preflight, local caps and explicit hosted-call rules. Lab commands require explicit
inputs; they do not select an implicit production store. The two executables
share the same owner authority model, so store selection still matters.

New G3/LME runs use financial protocol `rundb-local-budget/1`: per-attempt money
and caps live beside their work, and reports read totals without external funding
or settlement. Independent databases have independent caps. Allocation-era
run.db files/configs are refused before writes; keep their pinned binaries for
inspection or completion. Start a new directory for the new protocol. Native
Minerva store schemas are unchanged by this financial transition.

New E1 extraction and answer runs use `e1-local-budget/1` in their freeze/manifest
and keep work plus money in each run's `work.db`. `ledger_path` is historical
read-only metadata. Source exports, model requests, prompts and scoring stay
independent of financial storage. See [E1 evaluation](e1/evaluation/README.md).

The shared `money` package owns arithmetic and monetary effects. Native attempts
write the product store; G3/LME attempts write their `run.db`; E1 attempts write
`work.db`. Each start/reserve and result/accounting pair commits together. The
arm executor has no second settlement step after its model caller returns.
Reports and JSONL exports only read those histories. A combined report sums
known spend, open reserves and unknown reserves separately, once per authoritative
attempt history; it never adds a native expense to its historical funding copy.
Subscription usage and CLI USD equivalents remain informational, without priced
USD exposure. Historical allocation/JSONL runs stay on their pinned binaries;
new binaries neither convert nor resume them automatically. The separate Python
`ownerbench` retains its own JSONL ledger and caps; this Go transition does not
migrate that tool or its private data.

## Synthetic evaluation

`minerva-lab eval` runs versioned synthetic suites through the public Go API only,
each case in a fresh temporary store; gold answers are never imported. The M0a
suite covers ChatGPT branches, exact UTF-8 spans, delete/restore lifecycle,
instance isolation and the B0 literal-search baseline:

```sh
go run ./cmd/minerva-lab eval --help
go run ./cmd/minerva-lab eval --suite testdata/eval/m0a/manifest.json --output /tmp/minerva-m0a-run
go run ./cmd/minerva-lab eval --suite testdata/eval/m0a/manifest.json --profile B1 --output /tmp/minerva-b1-run
```

Profiles: `B0` (default, legacy literal FTS), `B1` (evidence index: exact + normalized
RU/EN lexical routes) and `B3-contract` (adds a vector route with the deterministic fake
embedder; it checks contracts only and reports no retrieval-quality metrics).

The destination must not exist. See [`testdata/eval/m0a/README.md`](../testdata/eval/m0a/README.md) for the fixture
format, limits and what the report does and does not measure.

## Short-sleep probe

[`shortsleep/`](shortsleep/README.md): experimental stand (not a product). A cheap model re-reads finished days of listed Aluna conversations and proposes person/event card changes; read-only on Minerva, switchable (`short_sleep=false` by default), results private, nothing written to memory.
