// Package storage defines atomic persistence and detachable search contracts.
// Implementations must enforce current policy and deletion state before release.
package storage

import (
	"context"
	"github.com/YegorMy/minerva/model"
)

type Artifact struct {
	ID, SpaceID, Digest, Blob string
	Size                      int64
}
type Batch struct {
	Conversations []model.Conversation
	Events        []model.Event
}

type ImportWriter interface {
	CheckArtifacts(context.Context, model.Auth, string, []Artifact) error
	BeginImport(context.Context, model.Auth, string, string, string, string, []Artifact) (string, error)
	CommitBatch(context.Context, model.Auth, string, string, Batch) (model.ImportReceipt, error)
	FinishImport(context.Context, model.Auth, string, string, string, int) error
}

type SyncFileState struct {
	Fingerprint, Stamp, Name string
	ArtifactID               string
	HasCursor                bool
	Cursor                   []byte
	VerifiedAt               int64
	ErasedPrefixEnd          int64
}

// SyncStore applies a changed input and its checkpoint in one transaction. The
// callback must use the supplied writer for every canonical import operation.
type SyncStore interface {
	SyncFiles(ctx context.Context, auth model.Auth, space, provider, origin string) (map[string]SyncFileState, error)
	SyncCursor(ctx context.Context, auth model.Auth, space, provider, origin, input string) ([]byte, error)
	SyncImport(ctx context.Context, auth model.Auth, space, provider, origin, input string, previous SyncFileState, state *SyncFileState, replay bool,
		ingest func(ImportWriter) (model.ImportReceipt, error)) (model.ImportReceipt, error)
}

type Repository interface {
	ImportWriter
	// RecoverImport is owner-only: a later completed replay must have the exact
	// space/provider/origin/fingerprint (including adapter version) of the broken
	// run. It marks running|failed as recovered and audits both IDs atomically;
	// no evidence, import counters or deletion state change. Repeat is a no-op.
	RecoverImport(ctx context.Context, auth model.Auth, space, runID, completedRunID string) (model.ImportRecoveryReceipt, error)
	OpenEvent(context.Context, model.Auth, model.SourceRef) (model.Event, error)
	OpenSpan(context.Context, model.Auth, model.SpanRef) (model.SpanQuote, error)
	EventHead(context.Context, model.Auth, string) (model.EventRef, error)
	LookupOccurrence(context.Context, model.Auth, model.OccurrenceSelector) (model.SourceRef, error)
	ContextForConversation(context.Context, model.Auth, string) (model.Context, error)
	RootContext(context.Context, model.Auth) (model.Context, error)
	OpenConversation(context.Context, model.Auth, string) (model.Conversation, error)
	SourceAround(context.Context, model.Auth, model.SourceAroundRequest) (model.SourcePage, error)
	SourceTimeline(context.Context, model.Auth, model.SourceTimelineRequest) (model.SourcePage, error)
	ListNodes(context.Context, model.Auth, model.NodeListRequest, model.ProjectMap) (model.NodeListResult, error)
	OpenNode(context.Context, model.Auth, model.NodeOpenRequest, model.ProjectMap) (model.NodeOpenResult, error)
	DeleteArtifact(context.Context, model.Auth, string) (DeleteReceipt, error)
	Close() error
}

// MemoryStatusReader reads branch-specific observations from a source store.
type MemoryStatusReader interface {
	MemoryStatus(context.Context, model.Auth, model.MemoryStatusRequest) (model.MemoryStatus, error)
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

// Limits on the normalized query passed to QueryLexical and QueryScopedLexical.
const (
	MaxLexicalQueryTerms = 64
	MaxLexicalQueryBytes = 4096
)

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
	// with zero counts is valid, unknown completeness is not). On success gen becomes ready and active. The preceding active generation stays readable;
	// older retired generations of that space and kind are collected in the same transaction.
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
	// QueryScopedLexical selects source chunks inside scope before BM25 top-k.
	QueryScopedLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int, scope model.SourceScope) (model.QueryPage, error)
	// QueryScopedVectors selects source chunks wholly inside scope before cosine top-k.
	// It never falls back to the whole generation, and does not load a whole RAM matrix.
	QueryScopedVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, scope model.SourceScope) (model.QueryPage, error)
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

// AutoQuoteStore is the narrow seam of automatic quotes: one selection per query, then both candidate
// branches limited by it before their top-k. A store that lacks it cannot serve such a query; it is
// never answered by a global search. *sqlite.Store implements this interface.
type AutoQuoteStore interface {
	AutoSelection(ctx context.Context, auth model.Auth, space, contextID string) (*AutoSelection, error)
	QueryAutoLexical(ctx context.Context, auth model.Auth, space, gen, query string, k int, sel *AutoSelection) (model.QueryPage, error)
	QueryAutoVectors(ctx context.Context, auth model.Auth, space, gen string, vec []float32, k int, sel *AutoSelection) (model.QueryPage, error)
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
// short read transaction; authorization and SourceRead are checked inside.
// *sqlite.Store implements this interface.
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
