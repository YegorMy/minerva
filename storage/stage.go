package storage

import (
	"context"

	"aluna/minerva/model"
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
