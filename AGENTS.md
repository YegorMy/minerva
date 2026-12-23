# Minerva engineering conventions

## Simplicity first (owner, 2026-11-11) — overrides any other rule here

- The more complex, the worse. Minerva and its eval harness run in a controlled environment: one operator, one machine, one process per run, no adversary. The stakes are lower than in Hephaestus, whose agents act across the whole system; do not bring Hephaestus-grade defences here.
- Write plain, readable code. Prefer deleting to adding. No abstraction, interface, option or extension point without two real callers today. No multi-process ownership, takeover, lease tokens, fencing, tamper-evident journals or paging cursors in eval code.
- Before adding a safeguard, name the concrete failure it prevents. If it is not money, a wrong result score, loss of the owner's stored data, or a repeat of an incident that actually happened, do not add it.
- Reviews: a finding blocks a change only in those four classes. Everything else is a note, never a blocker; the reviewer states the class of each finding. Do not grow scope because a reviewer imagined a scenario.
- One clear test per behaviour. Crash and fault matrices only on the money path. A design note longer than the code it describes is a smell: shorten both.
- When a slice grows beyond what its job needs, stop and simplify before asking for review. Report net lines added/removed with every slice.

## Conventions

- Minerva is a standalone Go module under `github.com/YegorMy/minerva`, not the Aluna application. It must work on its own, as a CLI or an MCP server plugged directly into Claude Code or Codex. No mandatory imports from Aluna, Hephaestus, Primus, Mind, model providers, or agent runtimes. Minerva owns memory-job orchestration and scheduling. CLI/MCP hosts may launch its entry point and call its public API; Hephaestus does not control or launch Minerva memory jobs.
- Morpheus (sleep: consolidation, summaries, extraction) is part of Minerva, a package inside this module, not a separate component. It sits above canonical storage, calls models only through a `Runner` adapter, and writes through the same public API as agents, with author and revision checks. Canonical storage never calls a model, and Minerva stays fully usable without any model run.
- Keep provider adapters, canonical persistence, search projections, and host policy gates behind the public contracts. Source data never supplies execution authority.
- Every CLI command and command group MUST support both `--help` and `-h`, including nested commands. Successful help exits zero and must not create/open databases, capture inputs, make network calls, or mutate files.
- Help must document syntax, flags, defaults, examples, relevant limits, output format, and destructive/privacy implications. Unknown flags and malformed invocation exit nonzero; errors must not echo conversation contents or secret payloads.
- Whenever a command is added or changed, update its help and table-driven help tests in the same change. Keep README command examples executable.
- Long-running CLI progress belongs on stderr, never JSON stdout. Keep a silent mode, report measured work without invented totals/ETAs, and stop/join progress rendering on completion, failure, or cancellation. Libraries expose optional observers instead of printing.
- Require explicit source paths and destructive confirmation. Test only synthetic fixtures unless the owner explicitly selects private input.
- Use real SQLite/filesystem integration tests for durability, rollback, scope isolation, idempotency, deletion, rebuild, backup, and restore. Do not substitute mocks for transactional guarantees.
- Run formatting, `go vet ./...`, `go test ./...`, `go test -race ./...`, and a CGO-disabled build before declaring the prototype verified. Report unmeasured performance and unsupported formats honestly.
