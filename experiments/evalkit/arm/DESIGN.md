# evalkit/arm: Arm seam (types-only checkpoint)

Status: design checkpoint for review by Sol. Types and cheap validators only. No executor,
no I/O, no model or tool calls, no storage schema. Nothing outside this directory changes.

## Purpose

Four new LME cells (`raw`, `hybrid`, `agent-raw`, `agent-drill`) must run through one
executor with identical model/effort, accounting, retry and stop semantics, one final
envelope and a blind judge. A strategy ("arm") decides what to do next; it never performs
effects. This package defines that narrow protocol and nothing else.

## The seam

```text
CaseInput + ArmSpec + State + Observation -> (State', exactly one Decision)

Decision    = ModelRequest | ToolRequest | Final | Stop      (closed sum)
Observation = ModelObservation | ToolObservation             (closed sum)
Arm         = Spec(); Begin(CaseInput); Advance(State, Observation)
```

`Begin` and `Advance` are pure and deterministic: no I/O, no clock, no randomness, no
hidden retrieval. State is opaque, versioned bytes owned by the arm; the executor
persists it and hands it back. The bootstrap retrieval (`SearchEvidence(question)` for
agent-raw, `Recall(question)` for agent-drill, static retrieve+pack for static arms) is
an explicit first `ToolRequest`, not a side effect of `Begin`.

Static arms: after an explicit bootstrap tool step (if the arm needs retrieval) the arm
returns one `ModelRequest`, then `Final` on the accepted payload.
Agent arms: the model emits an application-level envelope, exactly `final` or one
`tool(name,args)`; no native provider tools; Runner still sees a plain JSON request.

## Invariants (binding for the executor; encoded where cheap)

Ownership
- The executor owns model and tool effects, technical retries, unknown handling,
  lease/fence, journal, counters and limits. The arm sees only committed observations.
- A raw `runner.Result` (unknown, cancelled, failed) is never shown to an arm. Retry
  whitelist and terminal classification belong to the executor. Parsed final/no, model
  refusal, unknown outcome, limit exceeded and policy error never become "try harder".
- Unknown after dispatch is not resent; its reservation is held; dependent turns do not
  start.

Identity levels (kept distinct in storage)
- Parent logical task `(case, cell, replicate)`: one terminal answer; caps live here.
- Child decision step `(parent, turn)`: one accepted decision; stable hash with parent hash.
- Attempt `(step, ordinal)`: one paid call. A technical retry is a new attempt of the
  same decision, not a new turn.
- Arm ID/version (implementation) vs cell identity (arm + extractor/retrieval/tool/
  prompt/schema/rendering/budget/step policy) vs case store identity (snapshot, scope,
  source content, generations, extraction pins) vs call/step identity.

Budget and admission
- Admission and reserve happen before EVERY paid attempt, with the actual request
  fingerprint and the grown input/history size. Technical retry is an attempt.
- The per-cell loop reserve is an allocation ceiling only; the same spend is never
  counted both as loop reserve and as the sum of charged attempts.
- N (`Limits.MaxDecisions`) counts model decisions including the final. If the model
  picks a tool on turn N the outcome is `step_limit`; that tool is not executed and no
  free extra final call is made. A "N tools + final" variant would be a different pin.
- Technical retries per decision have a separate ceiling (`MaxTechnicalRetriesPerDecision`).
- Byte caps cover ALL delivered retrieval material: bootstrap, recall, evidence, raw
  results, headers, citation metadata and repeated or paged portions. Caps: per tool
  result and per case. The size of every actual model input (history included) is checked
  before admission. Truncation is deterministic whole-unit; the truncation notice is part
  of the transcript.

Tool results and handles
- A tool result is stored as bytes + SHA-256 with code, coverage, ordering, truncation,
  delivered bytes, immutable store/index identity and parent decision hash. A SHA alone
  is insufficient for crash replay. Replay reuses stored bytes; it never re-calls a tool.
- Crash before the tool result commit may repeat the same call only against the same
  immutable snapshot/policy; a changed source is drift, not a different transcript.
- Model-facing references are opaque per-case `Handle`s for an already issued
  MemoryRef with exact revision. Evidence is reachable only through a handle of the same
  case; a cursor is bound to its handle and snapshot. Foreign, stale or guessed handles
  are refused (typed `refused`, not a crash). `can_drill_down` does not promise support:
  empty, unavailable and truncated are distinct.
- No-hit is a typed result (`no_hit`). A route failure is `route_failed`, never no-hit.
- No shell/web, memory writes, external sources or subagent tools in a benchmark arm.

Outcomes
- Every terminal outcome (final, step_limit, budget_blocked, failed, unknown,
  protocol_error, tool_refused, drift) stays in the scheduled denominator. After sealed
  eval arms, order and questions are not swapped or selectively re-run.
- `Final` is the only success path for a logical answer; an accepted tool turn is not an
  accepted answer. Final is validated by the shared final-envelope adapter and citation
  map, outside this package.

Blindness
- `CaseInput` carries no gold, label, question type or evaluator metadata. Judge never
  sees cell, tool trace or fingerprints.

Frozen G3 identities are not touched: `CellKey`, `CalCells`, `AnswerPlan`,
`AttemptPolicy`, `BudgetPin`, rundb `specDoc` and judge CellName strings. New arms get new
names, a new sealed registry and a new manifest version. `ArmSpec.Identity` is the
canonical bytes the cell identity hashes; this package never hashes it.

## Contents

| File | Content |
|---|---|
| `arm.go` | `ArmID`, `Kind`, `ToolSpec`, `Limits`, `ArmSpec`, `CaseInput`, `State`, `Usage`, `Decision` sum, `Observation` sum, `Arm` |
| `outcome.go` | `TerminalOutcome`, `ToolCode` and validity checks |
| `exec.go` | `Handle`, `HandleTable`, `Outcome`, `Executor` signatures (no implementation) |

## Left out of this checkpoint

Storage tables and migrations; fake static+agent loop; final-envelope adapter and
citation map; tool dispatcher; admission/reserve types (belong to the evalkit base);
retry whitelist as code; truncation algorithm; prompt/schema texts; concrete arms;
`ModelObservation`/`ToolObservation` hash verification (SHA fields are carried, not checked).

## Open questions for Sol

1. `ModelRequest` and `Usage` are minimal mirrors, not `runner.Request`/`runner.Usage`
   (the package stays import-free). Import `runner` instead, or keep the mirror and map
   in the executor? The mirror omits `AttemptID`, `TaskID`, `Labels` and `Limits`
   (executor-owned).
2. Request fingerprint: computed by the executor from `ModelRequest` + pinned profile
   (assumed), not visible to the arm. Agreed?
3. `MaxDeliveredBytes` is per case and includes bootstrap. Should bootstrap have its own
   sub-cap so the agent arms' remaining budget is equal by construction?
4. Handle derivation: per-case table with sequential `h1,h2,...` in delivery order, or
   HMAC of (case pin, MemoryRef, revision)? Sequential is replay-friendly but order-
   dependent; the choice changes transcript bytes and hence cell identity.
5. `Stop` from an arm: draft allows only `step_limit` and `protocol_error`; executor-only
   outcomes (`budget_blocked`, `failed`, `unknown`, `tool_refused`, `drift`) are rejected
   by `ValidateDecision`. Is `step_limit` arm- or executor-detected (the executor knows N;
   the arm may not count)? Draft leans executor, with arm-emitted as a fallback.
6. Should `State.Version` be an arm-schema version only, or also bind `ArmSpec` identity so
   a resumed run with a changed arm refuses to `Advance`?
7. `Final.Cited` are handles; validation that each was actually delivered, and disclosure
   to the evaluator via `HandleTable`, is executor-side. Agreed?
8. `ToolSpec.ArgsSchema` uses the Runner JSON Schema subset. Acceptable?
9. `Cursor` is a distinct opaque type from `Handle`; `HandleTable` binds it to handle +
   snapshot. Should the table own cursor issuance (as drafted) or the dispatcher?
