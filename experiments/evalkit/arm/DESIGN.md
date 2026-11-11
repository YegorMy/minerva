# evalkit/arm: Arm seam, executor and static arm (fakes only)

Status: the seam types, validators, an executor over narrow effect interfaces, a generic
static arm and an in-memory handle table, tested with fakes (`armtest`). No rundb/attempt
wiring, no real model or tool calls, no storage schema, no real agent prompts. Nothing
outside this directory changes.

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
- N (`Limits.MaxDecisions`) counts logical ModelRequests, including the one that returns
  final; a local `Final` costs no extra turn; a retry is a new attempt of the same turn.
  If the model picks a tool on turn N the executor (only) ends with `step_limit`; that tool is not executed and no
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
- Model-facing references are opaque per-logical-task `Handle`s (sequential, in
  committed delivery order) for an already delivered exact target: a `MemoryRef` with
  exact revision or a `SpanRef` with a mandatory lowercase 64-hex part SHA-256. Evidence
  is reachable only through a handle of the same task's table; a cursor is bound to its handle and snapshot. Foreign, stale or guessed handles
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
names, a new sealed registry and a new manifest version. The evalkit base hashes the
FULL canonical `ArmSpec` (id, version, kind, tools with schemas, bootstrap, every limit,
`PolicyConfig`); `PolicyConfig` is only part of that. This package never hashes.

## Contents

| File | Content |
|---|---|
| `arm.go` | `ArmID`, `Kind`, `ToolSpec`, `Limits`, `ArmSpec`, `CaseInput`, `State`, `Decision` sum, `OrderOK`, `TaskKey`, `ResumeBinding`, `Observation` sum, `Arm` |
| `outcome.go` | `TerminalOutcome`, `ToolCode` and validity checks |
| `exec.go` | `Handle`, `Cursor`, `HandleTarget`, `HandleTable`, `Outcome`, `Executor` |

## Left out

rundb/attempt/SQL adapters for `StepJournal`, `Admission`, `ModelCaller`; the real G3 pack
tool and LME dispatcher; real agent prompts and schemas; concrete paging; compiling
`ArgsSchema` with `runner.CompileSchema` (mandatory in the real seal; the executor only
takes a `ValidateArgs` hook, nil is allowed in the fake harness); `MaxModelInputBytes`
checked before admission and full `runner.Usage` settlement (both required in the next
wiring checkpoint).

## Sol review c4f3ba4 resolutions

| Item | Change |
|---|---|
| R1 | `HandleTarget` is exactly one of `model.MemoryRef` or `model.SpanRef` (existing types, no copy). `HandleTable` is scoped to the logical task (`TaskKey`: case, cell, replicate) and its snapshot; `Issue` only for material in a committed delivered result (a candidate dropped by packing gets no right, and issuance commits with the result). `IssueCursor`/`ResolveCursor` return the raw product cursor to the dispatcher with an ok flag. `CheckCursor` removed. |
| R2 | `step_limit` is executor-only: `ArmEmittable` is now `protocol_error` only. `Limits.MaxBootstrapBytes` (>= 0, 0 is not unlimited, <= per-result and total caps, counted in the total). `ArmSpec.Bootstrap` is a separate, non-model-visible tool; a bootstrap cap requires a bootstrap tool and vice versa. Order pinned: at most one bootstrap tool, then model, then [one tool, model]...; `OrderOK(history, next, spec)` rejects tool->tool, a late bootstrap, an unknown tool and a ModelRequest beyond N, before effects. The tool on turn N passes `OrderOK` and the executor turns it into `step_limit` without executing it. |
| R3 | `ArmSpec.Identity` renamed `PolicyConfig` and documented as part of the spec, not a trusted identity. `State.Version` is the state schema version only. `ResumeBinding{SpecDigest, Task, StorePin, LastStepHash, StateVersion}.Matches` is the pure equality check; the digest over the full canonical spec is computed in the evalkit base. |
| R4 | `ToolUnavailable` ("unavailable") added: valid handle with unavailable support, distinct from `no_hit`, `refused`, `route_failed`. |
| Q1 | Narrow `ModelRequest` kept; executor maps it to `runner.Request`. Lossy `Usage` removed from `ModelObservation`; executor stores full `runner.Usage`. No `runner` import. |
| Q2 | Executor alone computes the fingerprint (documented on `Executor`). |
| Q3 | Bootstrap sub-cap, same upper B0 for the two agent arms; no refund or padding to equalise remainders. |
| Q4 | Sequential `h1, h2, ...` by first committed delivery per task; same target reuses its handle; survives resume; policy is part of cell identity (documented on `Handle`/`HandleTable`). |
| Q5 | Executor-only, see R2. |
| Q6 | See R3. |
| Q7 | Source of truth is the parsed `Answer`; `Cited` is an optional cache that must match it; the shared final adapter checks delivered handles (documented on `Final`). |
| Q8 | Existing Runner JSON Schema subset; `ValidateDecision` documented as structural only; `ToolRequest.EffectiveArgs()` makes empty args `{}` so schema validation is never bypassed; invalid command is a protocol/refusal outcome, not a technical retry. `ArmSpec.Validate` requires valid JSON `ArgsSchema`. |
| Q9 | Table owns opaque cursor issuance/unwrap; dispatcher owns product cursor contents (`ResolveCursor`). |

Not resolved here: compiling `ArgsSchema` with `runner.CompileSchema` at seal needs the
`runner` import, so it is left to the executor/seal code (this package stays free of it).

## Executor slice (e02c639) and Sol review e02c639 resolutions

Files added: `effects.go` (narrow effect interfaces), `executor.go`, `static.go`,
`handles.go` (`MemHandleTable`), `citation.go`, `ids.go`, `armtest/` (fakes, scripted agent).

| Item | Change |
|---|---|
| R1 | A durable `ConfigBinding` (spec digest, task key, store pin, case SHA, profile id, initial state version; an empty profile id is rejected before any effect) is bound via `StepJournal.BindConfig` BEFORE any registration, admission or call, and is checked first on every run, resume and terminal fast path. Any mismatch, or a task with steps/terminal but no binding, returns `drift` with no journal mutation (no `SaveTerminal`). The committed prefix is then verified and its chain matched against the stored `ResumeBinding` before any arm code sees it. A decision that contradicts a committed step (Stop, Final, invalid decision, order/limit break inside the prefix) is replay drift, never a persisted terminal (`endDecision`). Tests: `TestSolChangedSpecCannotPoisonCommittedTask`, `TestSolChangedSpecBeforeFirstCommit`, `TestDriftDoesNotMutate`, `TestMissingConfigBindingWithStateIsDrift`. |
| R2 | `verifyRecord` checks shape and bytes against digests (model payload, tool result, delivered bytes, targets, cursor grant) before `Advance` or handle/cursor issuance. `chainNext` binds identity, payload digest, tool name/args digest, result digest, code, covered/truncated, delivered bytes, store/index identity, exact ordered targets (Span target and `PartSHA256` included) and the cursor grant. Tests: `TestSolReplayChecksPayloadDigest`, `TestSolReplayBindsExactTargets`, `TestReplayRejectsTamperedRecords`. |
| R3 | `AttemptRef.ID`, cursor tokens, the chain and the case digest use `frameHash`, a length-framed, domain-separated tuple hash. Tests: `TestSolAttemptIDsSeparateTasks`, `TestAttemptIDUnambiguous`. |
| D1 | Accepted: bootstrap `route_failed` ends `failed`, `refused` ends `tool_refused`. |
| D2 | Accepted after R1: `budget_blocked` is terminal for the sealed run; changing budget or spec is drift, not permission to continue. |
| D3 | The `[hN] text\n` rendering is a versioned rendering policy; the cap includes headers, newlines and the cursor line. `handle` and `cursor` are reserved top-level tool argument fields. Schema validation (`CompileSchema` and `ValidateArgs`) is mandatory in the real seal. |
| NextCursor | Pinned: on any truncation (cut by caps, or dispatcher code `truncated`) no cursor is issued and none is rendered; paging is out of scope until a paging contract exists. Test: `TestNextCursorDroppedWhenTruncated`. |
| Fakes | `MemJournal.Records` returns live nested pointers on purpose so tests can corrupt the journal; it is documented as such. |
