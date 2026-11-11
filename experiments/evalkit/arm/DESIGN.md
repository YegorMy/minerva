# evalkit/arm: one executor for static and agent arms

An arm decides what to do next; the executor performs every effect. This lets the four
LME cells (raw, hybrid, agent-raw, agent-drill) and the G3 static arms share one paid path:
same model and effort, same accounting, retries and stop rules, same final envelope.

```text
Arm:  Spec(), Begin(CaseInput), Advance(State, Observation) -> (State, Decision)
Decision    = ModelRequest | ToolRequest | Final | Stop
Observation = ModelObservation | ToolObservation
```

`Begin` and `Advance` are pure: no I/O, no clock, no hidden retrieval. A static arm is
bootstrap tool (retrieve + pack) -> one ModelRequest -> Final. An agent arm is bootstrap
tool -> model -> [one tool -> model]... where the model answers with `final` or one
`tool(name, args)` in a plain JSON envelope (no native provider tools).

## Rules the executor enforces

- **Order** (`OrderOK`): at most one bootstrap tool first (if the spec has one), then a
  model request; after each model tool-decision exactly one tool, then the next model
  request. Tool-to-tool chains are impossible.
- **N** (`Limits.MaxDecisions`) counts model decisions including the one that returns
  final. A tool chosen on decision N ends the task `step_limit` without running it and
  without an extra model call. Only the executor decides `step_limit`; an arm may stop
  only with `protocol_error`.
- **Money**: every paid attempt is admitted first. Only transport failures are retried,
  at most `MaxTechnicalRetriesPerDecision` times. `unknown` is terminal: never resent,
  the reserve stays held, no dependent step runs. refused -> failed, schema/protocol ->
  protocol_error, no retry. A refused admission -> `budget_blocked`; earlier steps stay.
- **Input size** (`Limits.MaxModelInputBytes`, must be > 0): an oversize model input ends
  `protocol_error` before registration, reserve or call.
- **Byte caps** over all delivered retrieval material: bootstrap sub-cap, per-result cap,
  total (repeats count). Truncation keeps whole items; a dropped item gets no handle.
- **Typed tool codes**: ok, no_hit, truncated, unavailable, refused, route_failed stay
  distinct. A failed or refused bootstrap ends the task.
- **Handles**: sequential `h1, h2, ...` per task, issued only for delivered items. The
  model may use only handles issued in this task (it can invent `h99`; that is a refused
  tool result). Citations in the final answer must be delivered handles (`CitationCheck`).
- **Resume**: committed model decisions are not called again, committed tool results are
  reused, an uncommitted tool call runs again. Nothing is paid twice; the outcome and
  counters equal an uninterrupted run.
- **Config pin** (`ConfigBinding`, compared with `==`): spec digest, profile, task key,
  store pin, case digest. Stored before the first effect; any difference is `drift`
  and writes nothing. The same applies if a tool reports another store identity.
- **Ids**: `AttemptRef.ID` is a length-framed hash of (case, cell, replicate, step,
  ordinal), so two different tasks can never share an attempt id (and a double final).
- Every terminal outcome stays in the scheduled denominator.

`CaseInput` carries no gold, label or question type. Frozen G3 identities (CellKey,
AttemptPolicy, BudgetPin, rundb specDoc, judge cell names) are not touched; new arms get
new names and a new manifest version.

## Files

`arm.go` types and `OrderOK`; `effects.go` the effect interfaces (journal, admission,
model caller, tool dispatcher); `executor.go`; `handles.go` handle table and
`CitationCheck`; `static.go`; `armtest/` fakes and a scripted agent; `armdb/` the rundb
bridge (red tests only so far).

## Simplification (owner, 2026-11-11)

Context: one operator, one machine, one process per run (the rundb process lock already
prevents concurrent runs), no adversary. The goal is to prove the memory works, so the
code protects money and fair results, not against tampering.

Removed: the transcript hash chain and per-record byte/SHA verification on replay;
`ResumeBinding`, `Outcome.TranscriptSHA256` and the SHA fields of observations; cursor
tokens and paging (`IssueCursor`/`ResolveCursor`, `NextCursor`); the handle-table
interface and its task scoping; the `Executor` interface and the `ValidateArgs` hook;
`HandleTarget` part-SHA checks; the tamper and replay-integrity probes; in `armdb` the
fenced-store interface, owner tokens, takeover and stale-claim tests (W05, W08), the
tamper subtests of W04 and the fence emulation in the fake store. The writer seam
becomes a single `WithTx` on the existing rundb handle.

Kept: config pin with drift-without-mutation, pinned order, executor-only `step_limit`,
transport-only retries, unknown handling, byte caps, typed tool codes, issued-handle
check and citation check, resume without re-calling the model, unambiguous ids, the
static arm.

**Complexity budget.** A review blocks only what leads to a double payment, a wrongly
scored result, or a repeat of a real incident. Everything else is a note, not a blocker.
Multi-process safety and tamper protection are not goals.

## Not done yet

rundb/attempt bridge (`armdb`, waits for the minimal `WithTx`), the real G3 pack tool,
agent prompts and schemas, schema compilation of tool arguments in the seal, full
`runner.Usage` settlement.
