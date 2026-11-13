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

The old source entry points have been replaced. Add the family or owner verb
before the original flags; do not change pinned inputs or saved run artifacts.

| Previous executable | Current invocation |
| --- | --- |
| `minerva-eval` | `minerva-lab eval` |
| `minerva-e1` | `minerva-lab e1` |
| `minerva-g3` | `minerva-lab g3` |
| `minerva-lme` | `minerva-lab lme` |
| `minerva-owner-probe` | `minerva-lab owner probe` |
| `minerva-owner-plan` | `minerva-lab owner plan` |
| `minerva-owner-ingest` | `minerva-lab owner ingest` |
| `minerva-bigmem-funding` | `minerva-lab owner funding` |
| `minerva-hivedocs` | `minerva-lab owner hivedocs` |
| `minerva-owner-index --data DIR ...` | `minerva --data DIR memory index build ...` |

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
laboratory tool; the [Hive index helper](cli/hivedocs/write_index.py) is also
invoked explicitly. The Go dispatcher does not launch legacy Go executables.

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
preflight, funding and explicit hosted-call rules. Lab commands require explicit
inputs; they do not select an implicit production store. The two executables
share the same owner authority model, so store selection still matters.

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


