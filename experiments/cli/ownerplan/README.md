# Owner ChatGPT metadata preparation

One-off offline launcher, separate from the product CLI. Uses the existing idle
`owner` store imported with `chatgpt-web` origin. It writes the corpus time binding
`Europe/Moscow`, reads canonical active-path source through storage APIs, and cuts
exact 16000-byte windows using the same segmenter as Driver. The same explicitly selected export is replayed through the adapter to count warning
codes (the store retains only their total); no records are reimported. No model requests,
credentials, extraction jobs, ledger entries or aggregate allocation.

```sh
go run ./cmd/minerva-lab owner plan --data ./owner-store --export ./chatgpt-export \
  --runner-config ./runner-luna-high.json --price-table ./luna-price.json \
  --prompt ./extraction-prompt-p2-v2.md --out ./new-ingest-plan
```

`--help` and `-h` have no side effects. The output directory must not exist.
`--provider`/`--origin` (default `chatgpt`/`chatgpt-web`) select one corpus per run;
ScopeID and `source_namespace` are `owner-<provider>`, zone stays Europe/Moscow.
`--export` is required only for chatgpt (warning replay) and ignored otherwise.
Runner provider may be `openai-compatible` or `openai-batch`. PLAN.json adds
provider, origin, conversation_count, visible_bytes and event_time_precision
(instant/day/not_after/none).

`PLAN.json` and stdout contain private conversation IDs, hashes and counts, with no
source text. `scope.txt` lists every conversation in the space, including empty
ones. `extract-config.json`, `instructions.txt` and `schema.json` prepare the exact
future extraction config: Luna high/16000, devrun framing and schema, 16000-byte
segments, metered/max_calls_per_work2, pinned Moscow binding. This tool performs
no extraction. Files have mode0600; directory0700.

Cost uses the pinned price table with uncached input tokens estimated per window
as ceil((wire+instructions+schema+4096)/4), output2000 including reasoning. It is
not measured usage. The sum of all worst-case reserves is separate from the
maximum K open reserves and is not the required allocation.

K=1/8/16/32 ETA uses ceil(windows/K)*29.4s, an optimistic model-only estimate from
the LME dev mean. It excludes wave-tail latency, provider rate limits, retries,
import, binding/segmentation and local indexing. Pilot measurements are needed
for a live ETA. Rerunning requires a new output directory; the identical time
binding is reused. Source or time-binding changes require a new plan/config.
