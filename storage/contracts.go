// Package storage defines atomic persistence and detachable search contracts.
// Implementations must enforce current policy and deletion state before release.
package storage

import (
	"aluna/minerva/model"
	"context"
	"time"
)

type Artifact struct {
	ID, SpaceID, Digest, Blob string
	Size                      int64
}
type Batch struct {
	Conversations []model.Conversation
	Events        []model.Event
}

type Repository interface {
	CheckArtifacts(context.Context, model.Auth, string, []Artifact) error
	BeginImport(context.Context, model.Auth, string, string, string, string, []Artifact) (string, error)
	CommitBatch(context.Context, model.Auth, string, string, Batch) (model.ImportReceipt, error)
	FinishImport(context.Context, model.Auth, string, string, string, int) error
	OpenEvent(context.Context, model.Auth, model.SourceRef) (model.Event, error)
	OpenSpan(context.Context, model.Auth, model.SpanRef) (model.SpanQuote, error)
	EventHead(context.Context, model.Auth, string) (model.EventRef, error)
	LookupOccurrence(context.Context, model.Auth, model.OccurrenceSelector) (model.SourceRef, error)
	ContextForConversation(context.Context, model.Auth, string) (model.Context, error)
	RootContext(context.Context, model.Auth) (model.Context, error)
	OpenConversation(context.Context, model.Auth, string) (model.Conversation, error)
	WriteMemory(context.Context, model.Auth, model.MemoryWrite) (model.Memory, error)
	MemoryHistory(context.Context, model.Auth, string) ([]model.Memory, error)
	DeleteArtifact(context.Context, model.Auth, string) (DeleteReceipt, error)
	Close() error
}

type SearchBackend interface {
	Search(context.Context, model.Auth, model.SearchQuery) (model.SearchPage, error)
	Rebuild(context.Context, model.Auth) error
}

// BackupBackend is optional: external persistence may supply its own implementation.
type BackupBackend interface {
	Backup(context.Context, model.Auth, string) error
}

// ExportBackend writes a versioned portable representation, not a DB backup.
type ExportBackend interface {
	Export(context.Context, model.Auth, string, string) error
}

type BlobStore interface {
	Put(context.Context, string, string, string) (string, error)
	Remove(string) error
}

type DeleteReceipt struct {
	ArtifactID     string `json:"artifact_id"`
	Events         int    `json:"events_denied"`
	Memories       int    `json:"memories_quarantined"`
	ServingDenied  bool   `json:"serving_denied"`
	PhysicalPurge  string `json:"physical_purge"`
	ExternalCopies string `json:"external_copies"`
}

// IndexStore is the storage seam for building and querying evidence-index generations.
// Every method takes the caller's auth and, where relevant, the space; a generation is
// always addressed by its exact ID and a missing or deleted one yields ErrNotFound, never
// a substitute. Mutations pass policy.IndexRebuild (owner); queries pass policy.SourceSearch;
// the host gate still applies. Transactions are short and never span embedding calls.
//
// Belief kinds (RFC-014 §9 R4; model.GenerationBeliefLexical and model.GenerationBeliefVector).
// The signatures are shared with the source kinds; the belief kinds behave as follows:
//   - BeginGeneration, PutDocuments, PutVectors, PublishGeneration, QueryLexical, QueryVectors and
//     DeleteGeneration accept the belief kinds.
//   - PutDocuments for a belief kind does not require SourceSpans: it validates, inside the write
//     transaction, the exact belief revision named by IndexDocument.Memory (it must be the current
//     head, in the same space, not quarantined or deleted) and recomputes the canonical evidence
//     closure of the belief. The supplied Roots must equal that closure and never grant access.
//     Target and roots are stored for purging.
//   - QueryLexical and QueryVectors route by the generation's kind and return DocHit.Memory
//     (the exact indexed revision) without Spans.
//   - Publishing a belief generation checks the memory and control watermarks taken at Begin,
//     the seal and the CAS on the active generation in one transaction.
//   - Deletion purges belief documents by their target belief and by their inherited roots.
//   - Source generations keep their semantics; a Remember does not force a source rebuild.
type IndexStore interface {
	// ScanSources reads one keyset batch of current event revisions of space in a single short
	// read transaction together with both watermarks. An event larger than lim.MaxBytes is
	// returned as SourcePart{Oversized: true} without text and the cursor advances (its body is not
	// loaded, so its Ref.Parts and Role are unknown: 0 and empty). MaxBytes bounds the stored event body
	// bytes read per call, a conservative memory bound rather than text-only bytes; MaxItems <= 10000 and
	// MaxBytes <= 256 MiB. An event the caller may not read (policy.SourceRead) fails the call with ErrDenied. Next is nil at the end.
	ScanSources(ctx context.Context, auth model.Auth, space string, cur model.SourceCursor, lim model.ScanLimits) (model.SourceBatch, error)
	// PutProjectionProfile stores a validated profile; idempotent by content-addressed ID.
	PutProjectionProfile(ctx context.Context, auth model.Auth, p model.ProjectionProfile) error
	// PutEmbeddingProfile stores a validated profile; idempotent by content-addressed ID.
	PutEmbeddingProfile(ctx context.Context, auth model.Auth, p model.EmbeddingProfile) error
	// OpenProjectionProfile returns the stored profile exactly as put, or ErrNotFound.
	OpenProjectionProfile(ctx context.Context, auth model.Auth, space, id string) (model.ProjectionProfile, error)
	// OpenEmbeddingProfile returns the stored profile exactly as put, or ErrNotFound.
	OpenEmbeddingProfile(ctx context.Context, auth model.Auth, space, id string) (model.EmbeddingProfile, error)
	// BeginGeneration creates a building generation of space and records the corpus and
	// control watermarks at start. embeddingID is required only for the vector kind.
	BeginGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind, projectionID, embeddingID string) (model.GenerationManifest, error)
	// PutDocuments writes a batch to a building generation only. In the write transaction it
	// revalidates every SpanRef: it exists, belongs to space, is the current revision, and its
	// event is neither deleted nor tombstoned. Any bad support rejects the whole batch
	// (ErrConflict or ErrDeleted). Same ID and content is idempotent; different content is ErrConflict.
	PutDocuments(ctx context.Context, auth model.Auth, space, gen string, docs []model.IndexDocument) error
	// PutVectors accepts vectors only for existing documents of this building generation, exactly
	// one per document. It rejects wrong dimensions, NaN/Inf, zero vectors under cosine, and
	// non-unit norm (tolerance 1e-3) when the profile says Normalized; it never normalizes silently.
	PutVectors(ctx context.Context, auth model.Auth, space, gen string, docIDs []string, vecs [][]float32) error
	// PublishGeneration atomically, in one transaction, checks that gen is building, both watermarks
	// equal those taken at Begin, the active generation of (space, kind) equals expectedActive, and
	// seal matches the actual counts (every vector document has exactly one vector; an empty corpus
	// with zero counts is valid, unknown completeness is not). On success gen becomes ready and active.
	// Any mismatch returns ErrConflict and the previous active stays.
	PublishGeneration(ctx context.Context, auth model.Auth, space, gen, expectedActive string, seal model.Seal) error
	// FailGeneration marks a building generation failed with a reason (e.g. "source_changed").
	FailGeneration(ctx context.Context, auth model.Auth, space, gen, reason string) error
	// DeleteGeneration removes a failed or retired generation with its documents, spans, FTS rows
	// and vector table in one transaction. An active generation or another space is ErrConflict or ErrDenied.
	// Ready and retired generations are otherwise immutable except for deletion cleanup.
	DeleteGeneration(ctx context.Context, auth model.Auth, space, gen string) error
	// ActiveGeneration returns the active generation of (space, kind) or ErrNotFound.
	ActiveGeneration(ctx context.Context, auth model.Auth, space string, kind model.GenerationKind) (model.GenerationManifest, error)
	// OpenGeneration returns the manifest of an exact generation of space or ErrNotFound.
	OpenGeneration(ctx context.Context, auth model.Auth, space, gen string) (model.GenerationManifest, error)
	// Watermarks returns the monotonic corpus (import changes) and control (delete, tombstone, restore) counters.
	Watermarks(ctx context.Context, auth model.Auth, space string) (corpus, control int64, err error)
	// FilterCurrent is the authoritative output filter: result[i] is true only if spans[i] is still
	// current, visible and not deleted for this caller within space. Retrieval calls it after routes
	// and before paging.
	FilterCurrent(ctx context.Context, auth model.Auth, space string, spans []model.SpanRef) ([]bool, error)
	// QueryLexical returns up to k text-free hits from exactly generation gen of space; scope and
	// generation are applied before top-k, with stable tie-break by (score, doc rowid).
	QueryLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int) (model.QueryPage, error)
	// QueryVectors returns up to k nearest text-free hits from exactly generation gen of space,
	// with the same scoping and tie-break as QueryLexical.
	QueryVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int) (model.QueryPage, error)
}

// BeliefStore is the storage seam for beliefs and corrections (RFC-014). It is separate from
// Repository. Policy: MemoryWrite for Remember and Revise;
// MemoryHistory for OpenMemory, Evidence and BeliefHistory; quotes additionally pass SourceRead.
// Premises, supersedes, targets and evidence must lie in the same space as the write.
//
// Rules fixed by RFC-014 §9:
//   - R1 root protection. Derived text (Statement, Correction.Rejected/Corrected/Reason, history,
//     export, index projection, embedder or reranker input) is released only if the caller passes
//     MemoryHistory AND may read every inherited source root. Roots are inherited transitively
//     through Premises; for a correction they are its Anchors plus the roots of its Targets, and
//     earlier revisions count too. Dropping a reference in a later revision never declassifies.
//     A deleted, missing or quarantined root makes the derived text unavailable; a root the caller
//     may not read is model.ErrDenied. Neither releases text anywhere.
//   - R2 freshness. A revision is current only after the whole premise closure was checked within
//     model.FreshnessBudget (MaxNodes, default 4096, separate from EvidenceRequest.MaxDepth).
//     Budget exhaustion yields model.FreshnessUnverified with ReasonTraversalLimit, never current,
//     and unverified text is not served by recall.
//   - R3 guard. The guarded set of a correction is its Anchors plus the transitive roots of its
//     Targets, with event revisions stored; an incoming write's own transitive roots are compared
//     with model.EvidenceOverlaps, so an inferred belief with premises cannot bypass the guard.
//     Acknowledges must name existing corrections of the same space visible to the caller and is
//     part of the digest. Terminal statuses (retracted, superseded, archived, expired) are never
//     revived by the guard; Revise checks its outcome AFTER the guard and rolls everything back on
//     incompatibility.
//   - R5 digests. Receipts of all writers share one (principal, request_id) namespace and are
//     tagged with a scheme: model.DigestLegacyMemoryV1, model.DigestBeliefV1, model.DigestReviseV1.
//   - R6 Revise. One outer SpaceID and RequestID, one outer receipt; nested writes have no own
//     request id and no own receipt. Remember requires a RequestID (BeliefWrite.ValidateForRemember).
type BeliefStore interface {
	BeliefWriter
	// OpenMemory returns exactly the requested revision with freshness computed at read time.
	// Quarantined or tombstoned memory is unavailable and carries no text; another space is
	// ErrDenied, never unavailable.
	OpenMemory(ctx context.Context, auth model.Auth, ref model.MemoryRef) (model.MemoryView, error)
	// Evidence walks the supports of an exact revision breadth-first and deterministically,
	// bounded by the request budgets, rechecking deletion and access on every page.
	Evidence(ctx context.Context, auth model.Auth, req model.EvidenceRequest) (model.EvidenceResult, error)
	// BeliefHistory returns all revisions of a belief in revision order.
	BeliefHistory(ctx context.Context, auth model.Auth, id string) ([]model.Belief, error)
}

// BeliefWriter is the canonical write half of BeliefStore (M1a.1b): Remember and Revise.
type BeliefWriter interface {
	// Remember writes one belief revision with CAS on ExpectedRevision (a CAS failure is a
	// *model.ConflictError carrying the current head) and idempotency on (principal, RequestID):
	// the same canonical digest returns the same receipt with Replayed=true, a different one is
	// ErrConflict. The recorded status can be forced to candidate by the correction guard; the
	// receipt names the corrections responsible.
	Remember(ctx context.Context, auth model.Auth, w model.BeliefWrite) (model.BeliefReceipt, error)
	// Revise stores an immutable correction and all its Writes in one transaction. Every target
	// must be the current head, otherwise a *model.ConflictError. Writes implicitly acknowledge
	// this correction. Idempotent on (principal, RequestID) like Remember.
	Revise(ctx context.Context, auth model.Auth, r model.ReviseRequest) (model.CorrectionReceipt, error)
}

// BeliefIndexSource feeds the belief index. It is separate from IndexStore.
type BeliefIndexSource interface {
	// ScanBeliefs reads one keyset batch of current heads of space (never quarantined) together
	// with the memory and control watermarks in a single short read transaction. Items carry the
	// verified source Roots (informational; PutDocuments must verify itself). Examined heads =
	// len(Items)+Ineligible+Skipped. An index build may publish as complete only when Skipped == 0
	// across the whole scan; Ineligible beliefs (quarantined, deleted or missing root or revision)
	// are correctly absent.
	ScanBeliefs(ctx context.Context, auth model.Auth, space string, cur model.BeliefCursor, lim model.ScanLimits) (model.BeliefBatch, error)
	// MemoryWatermarks returns the current monotonic memory (belief, correction and quarantine
	// commits; never an idempotent replay) and control counters of space, so a caller can report a
	// lagging belief index even when a query returns nothing. A correction moves both.
	MemoryWatermarks(ctx context.Context, auth model.Auth, space string) (memory, control int64, err error)
	// FilterCurrentMemory is the authoritative output filter: result[i] answers refs[i] with its
	// current head, freshness and reason at serving time. A revision that is not the head is never
	// current; deleted and quarantined memory is unavailable; an exhausted freshness budget is
	// unverified (model.ReasonTraversalLimit).
	FilterCurrentMemory(ctx context.Context, auth model.Auth, space string, refs []model.MemoryRef) ([]model.MemoryCheck, error)
}

// SourceManifestReader is the read seam of extraction (RFC-014 P2.0 §4.1). Each call is one
// short read transaction; authorization and SourceRead are checked inside. Declaration only:
// no implementation exists in P2.0.
type SourceManifestReader interface {
	// ListConversationProbes pages the cheap change signals of a space's conversations.
	ListConversationProbes(ctx context.Context, auth model.Auth, space string, cur string, limit int) ([]model.ConversationProbe, string, error)
	// ReadManifest returns the manifest without Windows (they are cut by extraction/segment).
	// denied, gone and tombstoned are a ReadStatus, never an empty manifest; unavailable is a
	// temporary or incomplete read and is never gone.
	ReadManifest(ctx context.Context, auth model.Auth, space, conversationID string) (model.SourceManifest, model.ReadStatus, error)
	// ReadSlice returns the exact bytes of one slice; a PartSHA256 mismatch is
	// model.ErrConflict (guard_source_changed).
	ReadSlice(ctx context.Context, auth model.Auth, s model.WindowSlice) ([]byte, error)
}

// ExtractionStore is the job/work/attempt/apply record seam of extraction (RFC-014 §5.3). It
// speaks only model types: storage never imports the extraction package. Declaration only:
// the implementation is P2.1 (migration 006), the CLI P2.4.
type ExtractionStore interface {
	// jobs / lease
	CreateJob(ctx context.Context, auth model.Auth, spec model.JobSpec) (model.JobRecord, error)
	// AcquireLease is a CAS on the job only; it does not protect work between jobs.
	AcquireLease(ctx context.Context, auth model.Auth, jobID, owner string, ttl time.Duration) error

	// observation
	RecordObserved(ctx context.Context, auth model.Auth, m model.SourceManifest, seq int64) (model.ConversationProgress, error)
	// MarkSourceStatus records a gone/tombstoned/denied/unavailable disposition as an ordered CAS on observedSeq.
	MarkSourceStatus(ctx context.Context, auth model.Auth, space, conversationID string, st model.ReadStatus, reason model.ReasonCode, observedSeq int64) error
	EnsureWork(ctx context.Context, auth model.Auth, jobID string, w model.WorkSpec) (rec model.WorkRecord, reused bool, err error)

	// execution: ONE transaction admits, reserves, writes the attempt intent and guard, and claims the epoch.
	AdmitAndClaim(ctx context.Context, auth model.Auth, jobID string, req model.AdmitRequest) (model.Claim, error)
	// FinishAttempt is idempotent per (ledger_id, attempt_id, kind); a stale fence is accounted, never selected.
	FinishAttempt(ctx context.Context, auth model.Auth, res model.AttemptResult, fence model.ClaimToken) error
	// SelectOutput selects at most one output per (WorkKey, Epoch) by CAS on the claim token.
	SelectOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch, attemptID, outputSHA string, fence model.ClaimToken) (selected bool, err error)
	// NewEpoch starts a new epoch explicitly (retry-stale or reactivation); it never edits the previous one.
	NewEpoch(ctx context.Context, auth model.Auth, workKey string, reason model.ReasonCode, seedOutputSHA string) (model.WorkEpoch, error)
	// PutArtifact stores an immutable content-addressed body linked to root; reading goes through ReadArtifact.
	PutArtifact(ctx context.Context, auth model.Auth, blob model.ArtifactBlob, root model.ArtifactRoot) error

	// apply
	// RecordApplyIntent durably stores the ApplyPlan, PlanSHA256, ApplyGuard and the sorted
	// []WorkFence (audit) before GuardedApplier is called; immutable.
	RecordApplyIntent(ctx context.Context, auth model.Auth, rec model.ApplyRecord) error
	// ClaimApply atomically claims or reclaims execution of a persisted apply (also retire-only);
	// it never changes the plan, guard or identities.
	ClaimApply(ctx context.Context, auth model.Auth, applyID, owner string, ttl time.Duration) (model.ApplyFence, error)
	RecordApplyOutcome(ctx context.Context, auth model.Auth, applyID string, o model.ApplyOutcome) error

	// authorized reads (resume works without a Runner)
	Progress(ctx context.Context, auth model.Auth, space, conversationID string) (model.ConversationProgress, error)
	Ownership(ctx context.Context, auth model.Auth, space, conversationID string) (model.OwnershipManifest, error)
	// LoadSelectedOutput returns the model-level envelope; the extraction layer decodes and validates the bytes.
	LoadSelectedOutput(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.SelectedOutput, error)
	LoadApply(ctx context.Context, auth model.Auth, applyID string) (model.ApplyRecord, model.ApplyPlan, error)
	// ReadArtifact needs a root the caller may read; a shared SHA grants nothing.
	ReadArtifact(ctx context.Context, auth model.Auth, sha256 string, root model.ArtifactRoot) ([]byte, error)

	// ledger: reads; writes happen inside AdmitAndClaim/FinishAttempt and the explicit reconcile.
	LedgerTotals(ctx context.Context, auth model.Auth, ledgerID string) (model.LedgerTotals, error)
	// ReconcileLedger is the operator seam (RFC-014 Q7): declared in P2.0, atomic idempotent
	// append-only behaviour in P2.1, CLI in P2.4.
	ReconcileLedger(ctx context.Context, auth model.Auth, req model.ReconcileRequest) (model.ReconcileResult, error)
}

// GuardedApplier is the new storage entry point for extraction writes (RFC-014 §6.3). The
// caller passes only the apply ID and the ApplyFence (not the dispatch ClaimToken); the store
// loads the persisted intent, materializes the plan itself and runs ONE transaction over the
// same rememberTx logic as Remember. Declaration only.
type GuardedApplier interface {
	ApplyGuarded(ctx context.Context, auth model.Auth, applyID string, fence model.ApplyFence) (model.GuardedApplyResult, error)
}
