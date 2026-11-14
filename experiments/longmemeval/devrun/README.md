# LME M4b development runner

From `minerva/`, build and estimate without a model or local server call:

```sh
go build -o /tmp/minerva-lab ./cmd/minerva-lab
/tmp/minerva-lab lme dev --config /absolute/path/m4b-dev.json --dry-run
```

After a separate owner GO, the same command with `--allow-hosted` instead of
`--dry-run` imports persistent case stores, drives P2, builds local indexes, answers
raw/c20_evraw with the shared Arm executor at 49152 bytes, prepares blinded LME
judge requests, and uses `attempt.RunTask` plus metered Anthropic accounting in run.db.
Progress goes to stderr; `--quiet` suppresses it. JSON stdout contains counts and
money, never questions, gold, source text or answers.

Example config (all paths can be absolute or relative to this file):

```json
{
  "BenchmarkRoot": "../benchmarks/longmemeval/lme-v1",
  "ExposureFile": "exposure.json",
  "RunDir": "run",
  "LunaProfile": "luna-high.json",
  "LunaPriceTable": "luna-price.json",
  "JudgeProfile": "haiku.json",
  "JudgePriceTable": "haiku-price.json",
  "EmbedProfile": "embedding.json",
  "RerankProfile": "reranker.json",
  "PromptFile": "extract.txt",
  "FinancialProtocol": "rundb-local-budget/1",
  "P2MaxUSD": "25",
  "RawMaxUSD": "2",
  "HybridMaxUSD": "2",
  "JudgeMaxUSD": "10",
  "Seed": "lme-m4b-dev/1",
  "N": 40,
  "P2Concurrency": 8
}
```

`FinancialProtocol` is required. Each database enforces its own explicit caps with
per-attempt accounting in the same transaction as the work. Summaries only read
costs; they do not enforce a global cap across independent databases. Retired
funding configs and run.db files are refused before writes. Inspect or finish
those archived runs with their pinned legacy binary; start a new directory for
this protocol. No automatic migration rewrites historical identities or receipts.
Rollback uses the legacy binary for legacy directories; keep the matching new
binary for local-budget runs. Never share a run directory across protocols.
The caps above are a proposal, not authorization to spend. `LunaPriceTable` is a
root `price-table/1` or `/2` for the **effective** Luna-high profile. It must cover
69632 input bytes (64 KiB plus framing) and 16000 output tokens with a sufficient
worst-case reserve, as verified by existing `answer.ReserveFor`. P2 uses 16000-byte
windows and existing `extraction.OutputSchema`; the prompt gets the pinned LME
time framing. `JudgePriceTable` is the existing tiered Anthropic table for the
effective Haiku API profile, 131072 bytes and its pinned output limit. Both
embedding and reranking must be local. No changes to the shared server are needed.

`exposure.json` has schema `lme-exposure/1`, `pilot_cases` (the historical 50
opaque IDs) and `case_ids` (their union with the three extraction-only dev cases).
Selection reads only IDs/type/abstention: deterministic per-stratum ranking,
round-robin among six types plus abstention, then sorted IDs. Dev3 and fresh
cases are not eligible. All inputs, references, seed and configuration are bound
into the plan ID; changed settings require a new run directory. With 53 excluded
cases the eval projection uses 447; no holdout text is read for that projection.

`--dry-run` creates no files and reads no actual credentials. It derives API
profiles with a synthetic key lookup (no requests). It measures P2 window counts
using the same segmenter as Morpheus, then estimates uncached tokens with explicit
heuristics: 4 bytes/token, P2 output 2000, answer output 512, judge output 256.
These are **not measured costs**. Stage reserve upper bounds are separate; judge
bounds include up to three protocol attempts. The illustrative four-cell eval
projection assumes up to six decisions per agent arm (14 answer calls and four
judge calls per case). It extrapolates P2 from dev and excludes dev spend and local
compute. The total is an estimate, not an additional global budget.

Every stage cap is pinned before paid work. P2 divides its cap by measured
window counts across stores before starting; those sub-caps sum exactly to the
stage cap. P2 runs up to eight independent case stores concurrently (configurable
`P2Concurrency`, 1–8, default 8), with Morpheus still sequential inside each store.
Index construction remains sequential to limit load on the shared local server.
Product-store ledgers account for P2 attempts. Raw/hybrid and judge use one
run.db with a separate local cap per scope. Reports sum known/open/unknown money
without allocating or settling it in an external ledger.

Restart with the same config. Accepted attempts replay; unknown attempts keep their
reserves and are not resent. A completed report is saved as `REPORT.json`.
Non-final answers and unparsed/failed/unknown/unrun judgments contribute zero to
correct while retaining the full planned denominator and separate reason counts.
`TokensPerCorrect` includes all reported answer attempts (input plus output,
including reasoning counted in output); it is null at zero correct or missing
usage. P2 and judge money are reported separately. This is Haiku-judged LME,
**not an official LongMemEval score**.

After the base run completes, estimate an agent-only follow-up with the same
`dev --config m4b-agents.json --dry-run` command and this thin config:

```json
{
  "ParentConfig": "m4b-dev.json",
  "RunDir": "agent-followup",
  "FinancialProtocol": "rundb-local-budget/1",
  "AgentRawMaxUSD": "2",
  "AgentDrillMaxUSD": "2",
  "JudgeMaxUSD": "5"
}
```

These caps are an example; execution with `--allow-hosted` needs a separate owner
GO. The completed parent `PLAN.sha256` and `REPORT.json` must match its config.
The new plan pins their identity, agent schema/policy and limits. Benchmark,
profiles, prices and source pins come from the parent. Ready indexes
are checked against its answer journal before any paid work; no stores, blobs or
journals are copied, and indexes are not rebuilt. P2 holes remain the same.

Only the two new cells and their judgments run. Each cell has a new scope and USD
cap in the new run.db; parent costs remain in their original databases.
Each case gets 6 model decisions including final, one technical transport retry
per decision, 16384 bytes per result and 49152 delivered bytes total. Both cells
start with a bounded retrieval of the question (raw search / belief recall);
bootstrap and repeat deliveries count toward the total. Cases run sequentially.
Unknown attempts keep their reserves and are not resent.

The new directory holds its own plan, journal and four-cell report. Old static
scores/tokens and P2 costs are inherited unchanged; old and new judge costs are
summed once. The parent report is unchanged. Follow-up estimates show inherited
costs separately and use measured parent static token means as an explicit proxy
for six decisions per agent cell; growing agent histories are not yet measured.

If answers completed but judging failed, recover only the judgments in a new run:

```json
{
  "ParentConfig": "m4b-dev.json",
  "RunDir": "judge-recovery",
  "FinancialProtocol": "rundb-local-budget/1",
  "JudgeOnly": true,
  "JudgeMaxUSD": "5"
}
```

Use `dev --config m4b-judge-recovery.json --dry-run` to price the saved final
requests offline; `--allow-hosted` execution needs the owner's separate GO. This
phase constructs only the judge adapter, reads the original answer journal
read-only, and caps only a new Anthropic judge scope. It does not open product
stores, run P2, answer again, embed or rerank. The new report preserves P2 and
answer usage/costs, replaces old judgment scores/reasons with the new judgments,
and includes old plus new judge expense once. The original report is unchanged.
The schema is a closed object with string explanation and a bounded free-string
verdict; the existing v2 rubric and input text are unchanged.

For the later agent phase, keep `ParentConfig` pointing to the original base config
and add `StaticJudgeReport: "judge-recovery/REPORT.json"`. It inherits corrected
static scores and judge costs while reusing the base stores and answer pins. The
report must identify the same base and retain its P2/answer money and usage.
No files are copied or SQL rows reset; follow-ups cannot be chained.
