package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// RFC-014 P2.0: types, pure validators and identity derivations for belief extraction jobs.
// Nothing here touches storage, a Runner or the clock. Hash forms follow RFC-014-p2-0 §3:
// sha256(domainTag || 0x00 || json) where json is encoding/json of a NAMED struct with
// fixed field order, no HTML escaping and no trailing newline; nil and empty slices both
// encode as []; sets are sorted by an explicit key; maps never enter a hash.

// ErrStale marks a guarded apply that must not proceed because the world moved. Use
// errors.Is(err, ErrStale) and errors.As(err, *StaleError) for the reason.
var ErrStale = errors.New("stale extraction state")

// StaleError carries the reason code of a guard failure.
type StaleError struct{ Reason ReasonCode }

func (e *StaleError) Error() string { return "stale extraction state: " + string(e.Reason) }
func (e *StaleError) Unwrap() error { return ErrStale }

// ReasonCode names why a window, item, set or apply ended up in a state (RFC-014 §10).
type ReasonCode string

// Output and window reasons.
const (
	ReasonSchemaInvalid       ReasonCode = "schema_invalid"
	ReasonWindowEmptyOK       ReasonCode = "window_empty_ok"
	ReasonWindowFailed        ReasonCode = "window_failed"
	ReasonWindowUnknown       ReasonCode = "window_unknown"
	ReasonWindowCancelled     ReasonCode = "window_cancelled"
	ReasonConfigMismatch      ReasonCode = "config_mismatch"
	ReasonFingerprintMismatch ReasonCode = "fingerprint_mismatch"
)

// Item reasons (item rejected).
const (
	ReasonItemDuplicateID               ReasonCode = "item_duplicate_id"
	ReasonItemUnknownAlias              ReasonCode = "item_unknown_alias"
	ReasonQuoteNotFound                 ReasonCode = "quote_not_found"
	ReasonQuoteAmbiguous                ReasonCode = "quote_ambiguous"
	ReasonEvidenceUnresolved            ReasonCode = "evidence_unresolved"
	ReasonActorRoleMismatch             ReasonCode = "actor_role_mismatch"
	ReasonStatementInvalid              ReasonCode = "statement_invalid"
	ReasonScopeInvalid                  ReasonCode = "scope_invalid"
	ReasonTimeInvalid                   ReasonCode = "time_invalid"
	ReasonSupersedesUnknownID           ReasonCode = "supersedes_unknown_id"
	ReasonSupersedesForwardRef          ReasonCode = "supersedes_forward_ref"
	ReasonSupersedesPredecessorRejected ReasonCode = "supersedes_predecessor_rejected"
	ReasonWriteValidateFailed           ReasonCode = "write_validate_failed"
	ReasonItemDenied                    ReasonCode = "denied"
	ReasonItemDeleted                   ReasonCode = "deleted"
)

// Item reasons (accepted with a caveat).
const (
	ReasonTimeAnchorUnknown ReasonCode = "time_anchor_unknown"
	ReasonTimeAnchorBound   ReasonCode = "time_anchor_bound" // anchor is a not_after bound: relative dates cannot start from it
	ReasonTimeZoneUnknown   ReasonCode = "time_zone_unknown"
	ReasonLangDropped       ReasonCode = "lang_dropped"
	ReasonForcedCandidate   ReasonCode = "forced_candidate"
)

// Window/output reasons.
const (
	ReasonAllItemsRejected ReasonCode = "all_items_rejected"
	ReasonEmptyApplied     ReasonCode = "empty_applied"
)

// Guard reasons (ErrStale).
const (
	ReasonGuardSourceChanged ReasonCode = "guard_source_changed"
	ReasonGuardSourceDenied  ReasonCode = "guard_source_denied"
	ReasonGuardPathChanged   ReasonCode = "guard_path_changed"
	ReasonGuardCorrectionNew ReasonCode = "guard_correction_new"
	ReasonGuardTargetMoved   ReasonCode = "guard_target_moved"
	ReasonGuardQuarantined   ReasonCode = "guard_quarantined"
	ReasonGuardAuthRevoked   ReasonCode = "guard_auth_revoked"
	ReasonGuardSetChanged    ReasonCode = "guard_set_changed"
	ReasonFenceLost          ReasonCode = "fence_lost"
	ReasonApplyFenceLost     ReasonCode = "apply_fence_lost"
)

// Replacement reasons.
const (
	ReasonHeldReplacementIncomplete  ReasonCode = "held_replacement_incomplete"
	ReasonHeldMappingFailures        ReasonCode = "held_mapping_failures"
	ReasonHeldProtectedOwned         ReasonCode = "held_protected_owned"
	ReasonHeldPolicyDisabled         ReasonCode = "held_policy_disabled"
	ReasonHeldTooLarge               ReasonCode = "held_too_large"
	ReasonHeldGuardIncompatible      ReasonCode = "held_guard_incompatible"
	ReasonHeldGroupForcedCandidate   ReasonCode = "held_group_forced_candidate"
	ReasonHeldSourceDenied           ReasonCode = "held_source_denied"
	ReasonHeldSourceUnconfirmed      ReasonCode = "held_source_unconfirmed"
	ReasonHeldReactivationUnproven   ReasonCode = "held_reactivation_unproven"
	ReasonHeldInstallationIncomplete ReasonCode = "held_installation_incomplete"
	ReasonOrphanedActive             ReasonCode = "orphaned_active"
	ReasonReactivated                ReasonCode = "reactivated"
	ReasonSourceGone                 ReasonCode = "source_gone"
	ReasonSourceTombstoned           ReasonCode = "source_tombstoned"
	ReasonGroupOutcomeIncompatible   ReasonCode = "group_outcome_incompatible"
)

// Execution reasons.
const (
	ReasonReuseCompleted  ReasonCode = "reuse_completed"
	ReasonDiscardedDup    ReasonCode = "discarded_duplicate"
	ReasonLateUnselected  ReasonCode = "late_unselected"
	ReasonSupersededEpoch ReasonCode = "superseded_epoch"
	ReasonBudgetExhausted ReasonCode = "budget_exhausted"
	ReasonBudgetUnknown   ReasonCode = "budget_unknown"
	ReasonNoWork          ReasonCode = "no_work" // nothing was left to prepare; budget did not block it
	ReasonLeaseLost       ReasonCode = "lease_lost"
	ReasonCommitUnknown   ReasonCode = "commit_unknown"
	ReasonRequestConflict ReasonCode = "request_conflict"
	ReasonApplyPartial    ReasonCode = "apply_partial"
	ReasonRawUnavailable  ReasonCode = "raw_unavailable"
)

// Versions and limits of the extraction contract.
const (
	ManifestVersion      = "source-manifest/1"
	TimeBindingVersion   = "time-binding/1"
	ConfigVersion        = "extraction-config/1"
	ApplyPlanVersion     = "apply-plan/1"
	WireFormatVersion    = "e1-opus-input-format/1"
	VisiblePartsVersion  = "visible-parts/2"
	MappingVersion       = "extraction-mapping/1"
	ResolverVersion      = "quote-resolver/2" // /2: whitespace, typography, markdown and case tolerant; /1 (ResolverExactVersion) was exact only
	ResolverExactVersion = "quote-resolver/1"
	ApplyPolicyVersion   = "apply-policy/1"
	TimePolicyVersion    = "time-policy/2" // /2: day-precision source times reach the wire and NormalizeTime
	MaxReplacementWrites = 512
	MaxReplacementBytes  = 8 << 20
)

// ---------------------------------------------------------------------------
// canonical hashing

// domainDigest is sha256(tag || 0x00 || json(v)); json has no HTML escaping and no trailing LF.
func domainDigest(tag string, v any) string {
	var buf bytes.Buffer
	buf.WriteString(tag)
	buf.WriteByte(0)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("model: canonical encoding of " + tag + ": " + err.Error()) // named structs of plain fields cannot fail
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// nz returns an empty non-nil slice for nil, so nil and empty encode alike.
func nz[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func invalid(format string, a ...any) error {
	return fmt.Errorf(format+": %w", append(a, ErrInvalid)...)
}

func canonicalJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("model: canonical encoding: " + err.Error())
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}
