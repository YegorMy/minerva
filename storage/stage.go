package storage

import (
	"context"

	"github.com/YegorMy/minerva/model"
)

// RFC-014 P2.2a seams: durable observation, time bindings and capture. They speak only model
// types; *sqlite.Store implements all of them. The declared SourceManifestReader
// (ListConversationProbes, ReadManifest, ReadSlice) is implemented as is, with
// ListConversationProbes documented as NON-authoritative: it is a hint and never a completeness
// proof or the basis of a terminal source disposition.

// SourceObserver scans scopes and issues durable, ordered observations.
type SourceObserver interface {
	// ScanProbes reads the whole scope in ONE read snapshot (paging is internal) and returns one
	// result. A scope above lim is a bounded refusal (Complete=false, Reason=scan_too_large).
	// A conversation of an origin with a running or failed import run is reported
	// unavailable/import_unsettled and carries no probe hash.
	ScanProbes(ctx context.Context, auth model.Auth, space string, lim model.ProbeScanLimits) (model.ProbeScan, error)
	// DiffProbes compares a scan with the caller's stored last probes (hash, status, reason).
	// Missing is empty unless the scan is Complete.
	DiffProbes(ctx context.Context, auth model.Auth, space string, scan model.ProbeScan) (model.ScanDiff, error)
	// ReadObservation reads one conversation in a single BEGIN IMMEDIATE transaction and issues a
	// monotonic Seq (for every status) from the caller's counter.
	ReadObservation(ctx context.Context, auth model.Auth, space, conversationID string) (model.Observation, error)
	// CorrectionsAffecting returns ids (no text) of corrections whose guarded set overlaps sources.
	CorrectionsAffecting(ctx context.Context, auth model.Auth, space string, sources []model.GuardSource) ([]string, error)
	// MarkSourceStatus records a source disposition as a CAS on observedSeq (seq below the stored
	// one is a no-op reported as a stale_observation StaleError). gone/tombstoned/denied/ok are
	// re-verified against the source inside the transaction (source_status_unproven otherwise).
	MarkSourceStatus(ctx context.Context, auth model.Auth, space, conversationID string, st model.ReadStatus, reason model.ReasonCode, observedSeq int64) error
}

// TimeBindingStore keeps immutable time bindings per (space, provider, origin, scope).
type TimeBindingStore interface {
	// PutTimeBinding is owner-only; it makes b the single active binding of its scope.
	PutTimeBinding(ctx context.Context, auth model.Auth, space string, b model.TimeBinding) (sha256 string, err error)
	// EffectiveTimeBinding resolves source (scope id = conversationID) -> corpus -> unknown (zero
	// binding, empty sha). Several matching active corpus candidates are binding_ambiguous.
	EffectiveTimeBinding(ctx context.Context, auth model.Auth, space, provider, origin, conversationID string) (model.TimeBinding, string, error)
}

// CaptureStore stores the exact input of a window and its guard before dispatch.
type CaptureStore interface {
	// CaptureWindow verifies the capture against the authorized source in one transaction and
	// stores it; the returned Guard (with CorrectionsSeen filled by the store) is the only guard
	// the caller may admit with.
	CaptureWindow(ctx context.Context, auth model.Auth, jobID string, c model.WindowCapture) (model.CaptureRef, error)
	// LoadCapture returns the stored capture. After source deletion the hash-only metadata is
	// returned together with model.ErrDeleted and a nil Input.
	LoadCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowCapture, error)
	// RecheckCapture compares the stored guard with the current source; informational only.
	RecheckCapture(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.CaptureCheck, error)
}

// OutcomeStore is the P2.2b-b1 publication seam: post-selection outcomes under a ProcessingFence.
// It deliberately has no apply, installation or lineage method (P2.3).
type OutcomeStore interface {
	// RejectAccepted: in one tx checks the fence (job live, LeaseTerm equals the job's current term, job owns
	// the work), that the epoch is accepted and unselected; marks the attempt rejected (selected stays
	// empty), writes the window outcome, work.state=failed/schema_invalid. Idempotent by (we, attemptID).
	// A wrong fence is fence_lost with no mutation. Spend is kept.
	RejectAccepted(ctx context.Context, auth model.Auth, rec model.SchemaInvalid, fence model.ProcessingFence) error
	// RecordMapping: one tx = fence check + selected output sha equals the stored selection +
	// ConfigID equals work.config_id and MapperID equals the pinned config's (else config_mismatch) +
	// body artifact (kind mapping, AND deps) + metadata + work.state. The same record is a replay (auth and fence
	// re-checked); a different result under the same key is ErrConflict.
	RecordMapping(ctx context.Context, auth model.Auth, rec model.MappingRecord, body []byte, fence model.ProcessingFence) error
	// LoadOutcome is an authorized read; Class derives from durable rows, Currency from RecheckCapture;
	// a deleted or denied body is Unavailable/Denied, never Empty.
	LoadOutcome(ctx context.Context, auth model.Auth, we model.WorkEpoch) (model.WindowOutcome, error)
	// LoadMapping reads mapping metadata and body; after source deletion the metadata is returned with ErrDeleted and a nil body.
	LoadMapping(ctx context.Context, auth model.Auth, we model.WorkEpoch, selectedOutputSHA, mapperID string) (model.MappingRecord, []byte, error)
	// ListUnmapped lists epochs of the job with a durable accept or select but without mapping or outcome.
	ListUnmapped(ctx context.Context, auth model.Auth, jobID string) ([]model.WorkEpoch, error)
}
