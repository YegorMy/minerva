# E1 extraction input (Opus)

One model call per conversation, per arm (A or B), per attempt. No screening, no batching across conversations.

System message: `common.txt` + "\n\n" + (`prompt-A.txt` | `prompt-B.txt`). User message: the conversation JSON below, serialized with `encoding/json` (no HTML escaping), fields in this order:

```json
{"conversation_id": "...", "context_id": "...", "events": [{"event_id": "...", "role": "user|assistant|tool|system", "speaker": null, "time": "2026-03-02T10:15:00Z", "text": "..."}]}
```

- `event_id` must uniquely address one event revision and one textual part (harness choice, e.g. `<event>#<revision>/<part>`); the harness maps it back to `(event_id, revision, part_index)`.
- Only events of the selected snapshot; deleted sources are absent. Non-text parts are omitted.
- Response schema: `schema.json` (subset accepted by Runner R1: no $ref/anyOf). The 32 KiB output cap of the protocol applies; truncation = failed attempt.

## Citation resolution (deterministic, harness)
- Lookup only inside the conversation, snapshot, revision and part given to this call. A quote is valid only if it occurs byte-for-byte in the cited event's text (after JSON decoding, no normalization). The span is the first occurrence; additional occurrences are counted as ambiguous, not rejected.
- A record is applied only if every one of its sources resolves. If any citation fails to resolve, the whole record is rejected and counted as extraction loss with diagnostics (which source failed and why); no partially supported record is kept.
- `basis: inferred` is checked by counting distinct resolved `(event, revision)` pairs after deduplicating refs. Fewer than two is recorded as an observable `inference_source_count_violation` (record kept, flagged). Whether the premises actually support the inference is judged only by the manual rubric.

## Retrieval serialization (equal for A and B)
- Embedding text = `text` only. Metadata is not embedded.
- Payload item for the answerer: `text`, `basis`, `record_kind`, `attribution`, `scope`, `valid_from`, `valid_to`, and source refs `(event, revision, part, utf8_start, utf8_end)` without quote text. Exact JSON packing is the harness's (Sol) choice, frozen in the manifest.
