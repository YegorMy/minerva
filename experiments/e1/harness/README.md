# E1 harness: offline checkpoint

`Pack` serializes whole admitted memory units into `{"memory":[...]}` under an explicit budget, at most 8192 UTF-8 bytes including all text, metadata, source refs and framing. It uses the existing rerank ordering (score descending, stable unit ID for ties), accepts at most 50 candidates, skips oversized or currently non-fitting units and continues. There is no five-result cutoff, refill, splitting or text normalization. The exact serialization is Go encoding/json, HTML escaping disabled, no trailing LF. `e1-memory-payload/1` is a draft protocol version until the experiment freeze.

Only `Unit.Text` is an embedding/rerank input. A derived record adds its allowlisted metadata, including subject and observed inference flags; a raw chunk includes text and refs. The payload contains no unit/attempt IDs, arm labels, model metadata, source quotes from provenance, or PartSHA256 diagnostics. Raw C text remains visible by design. Derived source refs use the same shape as raw refs.

Packing assumes admission has already validated the extraction record and every referenced source against the selected snapshot. Its shape checks are not citation validation. The future artifact adapter must drop an entire unit on an unavailable source and use only a complete terminal-ok artifact set. The packer does not claim to implement deletion or journal recovery.

`CompleteOutcomes` consumes an explicit frozen schedule of case/arm/replicate keys. Missing entries remain unrun, failed rows remain in the denominator, unscored rows cannot carry correctness, and duplicate or unplanned rows are errors. Main and repeat summaries remain separate. An incomplete group has null accuracy; a separately named correct/all lower bound is available when a score exists. This helper does not decide semantic correctness, citation sufficiency or absence.

This checkpoint has no network calls, embedding/index building, source export, artifact reader, answer Runner, blind packet generation or judge. Those follow the shared artifact API and G2/G3 freezes. All tests use newly authored synthetic data, not E1 questions or private export content.
