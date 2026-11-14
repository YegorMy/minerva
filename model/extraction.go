package model

// RFC-014 P2.0: types, pure validators and identity derivations for belief extraction jobs.
// Nothing here touches storage, a Runner or the clock. Hash forms follow RFC-014-p2-0 §3:
// sha256(domainTag || 0x00 || json) where json is encoding/json of a NAMED struct with
// fixed field order, no HTML escaping and no trailing newline; nil and empty slices both
// encode as []; sets are sorted by an explicit key; maps never enter a hash.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"aluna/minerva/runner"
)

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

// ---------------------------------------------------------------------------
// time binding (§2.2)

// TimeBinding is the versioned source/corpus calendar-zone binding stored with a split store.
type TimeBinding struct {
	Version   string `json:"version"` // TimeBindingVersion
	Provider  string `json:"provider"`
	Origin    string `json:"origin"`
	ScopeKind string `json:"scope_kind"` // source|corpus
	ScopeID   string `json:"scope_id"`
	Zone      string `json:"zone"` // IANA name
}

// Validate checks the shape; the zone name must load.
func (b TimeBinding) Validate() error {
	if b.Version != TimeBindingVersion {
		return invalid("time binding: version %q", b.Version)
	}
	if b.ScopeKind != "source" && b.ScopeKind != "corpus" {
		return invalid("time binding: scope kind %q", b.ScopeKind)
	}
	if b.Provider == "" || b.Origin == "" || b.ScopeID == "" {
		return invalid("time binding: provider, origin and scope id are required")
	}
	if b.Zone == "" || b.Zone == "Local" {
		return invalid("time binding: zone must be an explicit IANA name")
	}
	if _, err := time.LoadLocation(b.Zone); err != nil {
		return invalid("time binding: zone %q: %v", b.Zone, err)
	}
	return nil
}

// SHA256 is the "time-binding/1" digest of the named struct.
func (b TimeBinding) SHA256() string { return domainDigest(TimeBindingVersion, b) }

// ---------------------------------------------------------------------------
// config -> ConfigID (§3.1)

// ConfigID is a 64-hex identity of an ExtractionConfig. It is a string alias so the
// ID() method and the PlanReplacement/WorkKey parameters agree.
type ConfigID = string

// ExtractionConfig is the immutable configuration of extraction; any change is a new ConfigID.
type ExtractionConfig struct {
	Version           string         `json:"version"` // ConfigVersion
	PromptSHA256      string         `json:"prompt_sha256"`
	SchemaSHA256      string         `json:"schema_sha256"` // sha256(runner.Schema.Canonical())
	OutputSchemaVer   string         `json:"output_schema_ver"`
	RunnerProfile     runner.Profile `json:"runner_profile"`
	RunnerProfileID   string         `json:"runner_profile_id"` // RunnerProfileDigest(RunnerProfile)
	SegmentationSpec  string         `json:"segmentation_spec"` // segment.SpecSHA256()
	SegmentBytes      int            `json:"segment_bytes"`
	WireFormat        string         `json:"wire_format"`
	VisibleParts      string         `json:"visible_parts"`
	MappingVersion    string         `json:"mapping_version"`
	ResolverVersion   string         `json:"resolver_version"`
	ApplyPolicy       string         `json:"apply_policy"`
	TimePolicy        string         `json:"time_policy"`
	TimeBindingSHA256 string         `json:"time_binding_sha256"` // "" = no binding (zone unknown)
	SourceNamespace   string         `json:"source_namespace"`
}

// RunnerProfileDigest is the sha256 of the JSON encoding of a profile.
func RunnerProfileDigest(p runner.Profile) string { return domainDigest("runner-profile/1", p) }

// Validate checks required fields and that RunnerProfileID matches the full profile.
func (c ExtractionConfig) Validate() error {
	if c.Version != ConfigVersion {
		return invalid("extraction config: version %q", c.Version)
	}
	for name, h := range map[string]string{"prompt_sha256": c.PromptSHA256, "schema_sha256": c.SchemaSHA256, "runner_profile_id": c.RunnerProfileID, "segmentation_spec": c.SegmentationSpec} {
		if !isHex64(h) {
			return invalid("extraction config: %s is not a sha256", name)
		}
	}
	if c.TimeBindingSHA256 != "" && !isHex64(c.TimeBindingSHA256) {
		return invalid("extraction config: time_binding_sha256 is not a sha256")
	}
	if c.RunnerProfileID != RunnerProfileDigest(c.RunnerProfile) {
		return invalid("extraction config: runner profile id does not match the profile")
	}
	if c.SegmentBytes <= 0 {
		return invalid("extraction config: segment_bytes must be positive")
	}
	for name, v := range map[string]string{"output_schema_ver": c.OutputSchemaVer, "wire_format": c.WireFormat, "visible_parts": c.VisibleParts,
		"mapping_version": c.MappingVersion, "resolver_version": c.ResolverVersion, "apply_policy": c.ApplyPolicy, "time_policy": c.TimePolicy, "source_namespace": c.SourceNamespace} {
		if v == "" {
			return invalid("extraction config: %s is empty", name)
		}
	}
	return nil
}

// ID is the "extraction-config/1" digest of the named struct.
func (c ExtractionConfig) ID() string { return domainDigest(ConfigVersion, c) }

// ---------------------------------------------------------------------------
// window, work, epoch (§3.2)

// WindowKey is the sha256 identity of a window: the exact wire bytes plus source ranges.
type WindowKey string

// WindowKeySlice is the identity view of a WindowSlice (alias, time and zone are not part of it).
type WindowKeySlice struct {
	EventID       string `json:"event_id"`
	EventRevision int64  `json:"event_revision"`
	PartIndex     int    `json:"part_index"`
	Start         int    `json:"start"`
	End           int    `json:"end"`
	PartSHA256    string `json:"part_sha256"`
}

// WindowKeyInput is the canonical object hashed into a WindowKey.
type WindowKeyInput struct {
	SegmentationSpec string           `json:"segmentation_spec"`
	SegmentBytes     int              `json:"segment_bytes"`
	WireFormat       string           `json:"wire_format"`
	ConversationID   string           `json:"conversation_id"`
	ContextID        string           `json:"context_id"`
	WireSHA256       string           `json:"wire_sha256"`
	Slices           []WindowKeySlice `json:"slices"`
}

// ComputeWindowKey hashes the input under "window-key/1". The ordinal never enters.
func ComputeWindowKey(in WindowKeyInput) WindowKey {
	in.Slices = nz(in.Slices)
	return WindowKey(domainDigest("window-key/1", in))
}

type workKeyInput struct {
	SpaceID        string `json:"space_id"`
	Principal      string `json:"principal"`
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	ConfigID       string `json:"config_id"`
}

// WorkKey is the logical work: window x configuration x space x principal. It does not
// depend on job, attempt, ordinal or time.
func WorkKey(spaceID, principal, conversationID string, w WindowKey, cfg ConfigID) string {
	return domainDigest("extraction-work/2", workKeyInput{spaceID, principal, conversationID, string(w), cfg})
}

// WorkEpoch addresses one execution generation of a work. Epoch >= 1.
type WorkEpoch struct {
	WorkKey string `json:"work_key"`
	Epoch   int64  `json:"epoch"`
}

// Validate checks the shape.
func (e WorkEpoch) Validate() error {
	if !isHex64(e.WorkKey) || e.Epoch < 1 {
		return invalid("work epoch: need a 64-hex work key and epoch >= 1")
	}
	return nil
}

// ---------------------------------------------------------------------------
// source manifest (§4.1)

// ReadStatus is the outcome class of reading a source.
type ReadStatus string

const (
	ReadOK          ReadStatus = "ok"
	ReadDenied      ReadStatus = "denied"
	ReadGone        ReadStatus = "gone"
	ReadTombstoned  ReadStatus = "tombstoned"
	ReadUnavailable ReadStatus = "unavailable" // temporary failure or incomplete read; never gone
)

// ManifestEvent is one event of the visible path.
type ManifestEvent struct {
	EventID       string     `json:"event_id"`
	Revision      int64      `json:"revision"`
	ParentEventID string     `json:"parent_event_id"`
	Role          string     `json:"role"` // user|assistant|tool|system
	OccurredAt    *time.Time `json:"occurred_at"`
	Zone          string     `json:"zone"` // IANA; "" = unknown
	// SourceTime carries precision and source of the event time (time-policy/2). Nil for events
	// without one; an instant one equals OccurredAt, a day one leaves OccurredAt nil.
	SourceTime *SourceTime `json:"source_time,omitempty"`
	Ordinal    int64       `json:"ordinal"`
	// Speaker is the author name of the source message, if any. It is wire metadata taken from the
	// source revision (so covered by the revision) and stays out of SourceDigest.
	Speaker *string `json:"-"`
}

// ManifestPart is one visible part of the path.
type ManifestPart struct {
	EventID    string `json:"event_id"`
	Revision   int64  `json:"revision"`
	PartIndex  int    `json:"part_index"`
	Kind       string `json:"kind"`
	TextBytes  int    `json:"text_bytes"`
	TextSHA256 string `json:"text_sha256"`
}

// WindowSlice is one wire event of a window: a whole part or a rune-aligned slice of it.
type WindowSlice struct {
	Alias         string      `json:"alias"`
	EventID       string      `json:"event_id"`
	Role          string      `json:"role"`
	EventRevision int64       `json:"event_revision"`
	PartIndex     int         `json:"part_index"`
	Start         int         `json:"start"` // bytes of Part.Text
	End           int         `json:"end"`
	Sliced        bool        `json:"sliced"`
	PartSHA256    string      `json:"part_sha256"`
	OccurredAt    *time.Time  `json:"occurred_at"`
	Zone          string      `json:"zone"`                  // IANA from ManifestEvent.Zone; not part of WindowKey
	SourceTime    *SourceTime `json:"source_time,omitempty"` // from ManifestEvent; a day one has nil OccurredAt
}

// WindowRef is one extraction window of a manifest.
type WindowRef struct {
	Key        WindowKey     `json:"key"`
	Ordinal    int           `json:"ordinal"` // display only
	WireSHA256 string        `json:"wire_sha256"`
	WireBytes  int           `json:"wire_bytes"`
	Slices     []WindowSlice `json:"slices"`
}

// KeySlices returns the identity view of the slices.
func (w WindowRef) KeySlices() []WindowKeySlice {
	out := make([]WindowKeySlice, 0, len(w.Slices))
	for _, s := range w.Slices {
		out = append(out, WindowKeySlice{s.EventID, s.EventRevision, s.PartIndex, s.Start, s.End, s.PartSHA256})
	}
	return out
}

// SourceManifest describes what is visible for one conversation branch and how it is cut.
type SourceManifest struct {
	Version           string          `json:"version"`
	SpaceID           string          `json:"space_id"`
	ConversationID    string          `json:"conversation_id"`
	ContextID         string          `json:"context_id"`
	Provider          string          `json:"provider"`
	Origin            string          `json:"origin"`
	ActiveLeafEventID string          `json:"active_leaf_event_id"` // "" = unknown
	Path              []ManifestEvent `json:"path"`
	Parts             []ManifestPart  `json:"parts"`
	ProjectionVersion string          `json:"projection_version"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
	ProbeSHA256       string          `json:"probe_sha256,omitempty"`      // outside SourceDigest
	SourceDigest      string          `json:"source_digest,omitempty"`     // see ComputeSourceDigest
	WindowSetDigest   string          `json:"window_set_digest,omitempty"` // "" before segmentation
	Windows           []WindowRef     `json:"windows,omitempty"`           // outside SourceDigest
}

type sourceDigestInput struct {
	Version           string          `json:"version"`
	SpaceID           string          `json:"space_id"`
	ConversationID    string          `json:"conversation_id"`
	ContextID         string          `json:"context_id"`
	Provider          string          `json:"provider"`
	Origin            string          `json:"origin"`
	ActiveLeafEventID string          `json:"active_leaf_event_id"`
	Path              []ManifestEvent `json:"path"`
	Parts             []ManifestPart  `json:"parts"`
	ProjectionVersion string          `json:"projection_version"`
	TimeBindingSHA256 string          `json:"time_binding_sha256"`
}

// ComputeSourceDigest hashes what is visible: every field except ProbeSHA256, SourceDigest,
// WindowSetDigest and Windows. The path order is semantic and kept.
func (m SourceManifest) ComputeSourceDigest() string {
	path := make([]ManifestEvent, len(m.Path))
	for i, e := range m.Path {
		if e.OccurredAt != nil {
			t := e.OccurredAt.UTC()
			e.OccurredAt = &t
		}
		path[i] = e
	}
	return domainDigest("source-digest/1", sourceDigestInput{m.Version, m.SpaceID, m.ConversationID, m.ContextID, m.Provider, m.Origin,
		m.ActiveLeafEventID, path, nz(m.Parts), m.ProjectionVersion, m.TimeBindingSHA256})
}

type windowSetEntry struct {
	Key        WindowKey `json:"key"`
	WireSHA256 string    `json:"wire_sha256"`
	WireBytes  int       `json:"wire_bytes"`
}

type windowSetInput struct {
	SourceDigest     string           `json:"source_digest"`
	SegmentationSpec string           `json:"segmentation_spec"`
	SegmentBytes     int              `json:"segment_bytes"`
	WireFormat       string           `json:"wire_format"`
	Windows          []windowSetEntry `json:"windows"`
}

// ComputeWindowSetDigest hashes how a source was cut: the source digest, the segmentation
// settings and the ordered window identities (key, wire hash, wire size).
func ComputeWindowSetDigest(sourceDigest, spec string, segmentBytes int, wireFormat string, windows []WindowRef) string {
	es := make([]windowSetEntry, 0, len(windows))
	for _, w := range windows {
		es = append(es, windowSetEntry{w.Key, w.WireSHA256, w.WireBytes})
	}
	return domainDigest("window-set/1", windowSetInput{sourceDigest, spec, segmentBytes, wireFormat, es})
}

// ConversationProbe is the cheap change signal of one conversation.
type ConversationProbe struct {
	ConversationID string     `json:"conversation_id"`
	Provider       string     `json:"provider"`
	Origin         string     `json:"origin"`
	ProbeSHA256    string     `json:"probe_sha256"`
	Status         ReadStatus `json:"status"`
	Reason         ReasonCode `json:"reason,omitempty"`
}

// ---------------------------------------------------------------------------
// ownership (§4.2)

// MemberKey names one member of an apply plan, namespaced by work and epoch.
type MemberKey struct {
	WorkKey string `json:"work_key"`
	Epoch   int64  `json:"epoch"`
	Kind    string `json:"kind"`  // write|retire
	Local   string `json:"local"` // write: LocalID; retire: "<belief_id>@<revision>"
}

// Member kinds.
const (
	MemberWrite  = "write"
	MemberRetire = "retire"
)

// Less orders keys by (WorkKey, Epoch, Kind, Local).
func (k MemberKey) Less(o MemberKey) bool {
	if k.WorkKey != o.WorkKey {
		return k.WorkKey < o.WorkKey
	}
	if k.Epoch != o.Epoch {
		return k.Epoch < o.Epoch
	}
	if k.Kind != o.Kind {
		return k.Kind < o.Kind
	}
	return k.Local < o.Local
}

// Validate checks shape.
func (k MemberKey) Validate() error {
	if !isHex64(k.WorkKey) || k.Epoch < 1 || k.Local == "" {
		return invalid("member key: need a 64-hex work key, epoch >= 1 and a local id")
	}
	if k.Kind != MemberWrite && k.Kind != MemberRetire {
		return invalid("member key: kind %q", k.Kind)
	}
	return nil
}

// RetireLocal is the Local part of a retire MemberKey.
func RetireLocal(ref MemoryRef) string { return ref.ID + "@" + strconv.FormatInt(ref.Revision, 10) }

// OwnedItem is one belief revision written by an apply.
type OwnedItem struct {
	Key      MemberKey `json:"key"` // Kind=write
	Ref      MemoryRef `json:"ref"`
	Evidence []SpanRef `json:"evidence,omitempty"`
}

// Install states of a window (from the installation marker, never inferred from items).
const (
	InstallActive           = "active"
	InstallArchived         = "archived"
	InstallProtectedPartial = "protected_partial"
	InstallProtected        = "protected"
	InstallOrphaned         = "orphaned"
	InstallMoved            = "moved"
	InstallQuarantined      = "quarantined"
)

// Outcomes of an installation marker.
const (
	OutcomeApplied      = "applied"
	OutcomeEmptyApplied = "empty_applied"
	OutcomeRetired      = "retired"
)

// OwnedWindow is the installed state of one window.
type OwnedWindow struct {
	WorkKey   string      `json:"work_key"`
	WindowKey string      `json:"window_key"`
	Epoch     int64       `json:"epoch"`
	ApplyIDs  []string    `json:"apply_ids"`
	Items     []OwnedItem `json:"items"`
	Install   string      `json:"install"`
	Complete  bool        `json:"complete"`
	Outcome   string      `json:"outcome"`
	// ConfigID is the configuration this installation was made under (omitted when the
	// ownership record does not carry it).
	ConfigID string `json:"config_id,omitempty"`
}

// Protected reports whether the install state blocks destructive replacement.
func (w OwnedWindow) Protected() bool { return protectedInstall(w.Install) }

func protectedInstall(s string) bool {
	switch s {
	case InstallProtectedPartial, InstallProtected, InstallMoved, InstallQuarantined:
		return true
	}
	return false
}

// OwnershipManifest is the installed state of one conversation lineage.
type OwnershipManifest struct {
	ConversationID string        `json:"conversation_id"`
	AppliedSource  string        `json:"applied_source"`
	Version        int64         `json:"version"` // separate lineage CAS version, not max of children
	Windows        []OwnedWindow `json:"windows"`
}

// ---------------------------------------------------------------------------
// progress (§5.1)

// WorkState is the state of the COMPUTED output of the current epoch.
type WorkState string

const (
	WorkPending      WorkState = "pending"
	WorkClaimed      WorkState = "claimed"
	WorkSelected     WorkState = "selected"
	WorkMapped       WorkState = "mapped"
	WorkApplied      WorkState = "applied"
	WorkEmptyApplied WorkState = "empty_applied"
	WorkRejectedAll  WorkState = "rejected_all"
	WorkFailed       WorkState = "failed"
	WorkUnknown      WorkState = "unknown"
	WorkCancelled    WorkState = "cancelled"
	WorkHeld         WorkState = "held"
	WorkStale        WorkState = "stale"
	WorkDiscarded    WorkState = "discarded"
)

// WindowProgress is the per-window progress line.
type WindowProgress struct {
	WindowKey    WindowKey  `json:"window_key"`
	WorkKey      string     `json:"work_key"`
	Epoch        int64      `json:"epoch"`
	State        WorkState  `json:"state"`
	Install      string     `json:"install"`
	Reason       ReasonCode `json:"reason"`
	AttemptCount int        `json:"attempt_count"`
}

// Resolved: applied|empty_applied with Install active.
func (p WindowProgress) Resolved() bool {
	return (p.State == WorkApplied || p.State == WorkEmptyApplied) && p.Install == InstallActive
}

// Hole reports whether the window is a gap in coverage. Anything that is not resolved is.
func (p WindowProgress) Hole() bool { return !p.Resolved() }

// ConversationProgress is the observed/applied bookkeeping of one conversation.
type ConversationProgress struct {
	ConversationID   string           `json:"conversation_id"`
	ObservedManifest string           `json:"observed_manifest"`
	ObservedSeq      int64            `json:"observed_seq"`
	AppliedManifest  string           `json:"applied_manifest"` // "" until no hole remains
	SourceStatus     ReadStatus       `json:"source_status"`
	Windows          []WindowProgress `json:"windows"`
}

// Holes counts the windows that are holes.
func (c ConversationProgress) Holes() int {
	n := 0
	for _, w := range c.Windows {
		if w.Hole() {
			n++
		}
	}
	return n
}

// CanAdvanceApplied reports whether AppliedManifest may be set to ObservedManifest: the source
// was read fine, the observed manifest has windows' progress for it, and there is no hole.
// Success of a later window never advances it past an earlier hole.
func (c ConversationProgress) CanAdvanceApplied() bool {
	return c.SourceStatus == ReadOK && c.ObservedManifest != "" && c.Holes() == 0
}

// ---------------------------------------------------------------------------
// plan (§3.5)

// PlanOutput is one selected output a plan consumes.
type PlanOutput struct {
	WorkKey      string `json:"work_key"`
	Epoch        int64  `json:"epoch"`
	OutputSHA256 string `json:"output_sha256"`
}

// Member statuses of a plan.
const (
	PlanStatusActive     = StatusActive
	PlanStatusSuperseded = StatusSuperseded
)

// PlanMember is one write of a plan. RequestID, ID and Supersedes of Write stay empty; they
// are materialized later from the ApplyID.
type PlanMember struct {
	Key            MemberKey   `json:"key"`
	Write          BeliefWrite `json:"write"`
	SupersedesKeys []MemberKey `json:"supersedes_keys"`
	Status         string      `json:"status"` // active|superseded (born-superseded predecessor)
}

// PlanRetire archives one owned belief revision.
type PlanRetire struct {
	Ref              MemoryRef `json:"ref"`
	ExpectedRevision int64     `json:"expected_revision"`
	// Key names the owner: Kind=retire, Local=RetireLocal(Ref), (WorkKey, Epoch) of the owner.
	Key MemberKey `json:"key"`
}

// PlanUninstall retires the installation (marker and lineage entry) of one window of a
// conversation, independently of any belief revision: a committed-empty window owns no beliefs
// but its installation still has to move atomically with the replacement. (WorkKey, Epoch)
// is the exact installation being retired; WorkKey must be the work of (ConversationID,
// WindowKey) under the plan's space, principal and the configuration of the retired
// installation. ConfigID is that OLD configuration (a config change A->B retires A's work
// while the plan itself is for B) and is mandatory: Validate refuses an empty or malformed
// ConfigID and recomputes WorkKey from (conversation, window, ConfigID). It is never
// defaulted to the plan's or the current configuration.
type PlanUninstall struct {
	ConversationID string `json:"conversation_id"`
	WindowKey      string `json:"window_key"`
	WorkKey        string `json:"work_key"`
	Epoch          int64  `json:"epoch"`
	ConfigID       string `json:"config_id,omitempty"`
}

// WorkEpoch is the installation identity.
func (u PlanUninstall) WorkEpoch() WorkEpoch { return WorkEpoch{u.WorkKey, u.Epoch} }

func uninstallLess(a, b PlanUninstall) bool {
	if a.WorkKey != b.WorkKey {
		return a.WorkKey < b.WorkKey
	}
	return a.Epoch < b.Epoch
}

// PlanSource is a conversation (and its digest) the plan was derived from.
type PlanSource struct {
	ConversationID string `json:"conversation_id"`
	SourceDigest   string `json:"source_digest"`
}

// Plan kinds.
const (
	PlanItem        = "item"
	PlanGroup       = "group"
	PlanReplacement = "replacement"
)

// ApplyPlan is the symbolic, derived-ID-free description of one apply unit.
type ApplyPlan struct {
	Version   string       `json:"version"`
	Kind      string       `json:"kind"`
	SpaceID   string       `json:"space_id"`
	Principal string       `json:"principal"`
	ConfigID  string       `json:"config_id"`
	Outputs   []PlanOutput `json:"outputs"`
	Members   []PlanMember `json:"members"`
	Retire    []PlanRetire `json:"retire"`
	// Uninstall lists the window installations retired by a replacement (omitted from the
	// canonical form when empty, so plans without it keep their digests).
	Uninstall        []PlanUninstall `json:"uninstall,omitempty"`
	Sources          []PlanSource    `json:"sources"`
	OwnershipVersion int64           `json:"ownership_version"`
	SetID            string          `json:"set_id"`
}

func refLess(a, b MemoryRef) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return a.Revision < b.Revision
}

type setIDInput struct {
	Outputs   []PlanOutput    `json:"outputs"`
	Retire    []PlanRetire    `json:"retire"`
	Uninstall []PlanUninstall `json:"uninstall,omitempty"`
}

// ComputeSetID is the identity of a replacement set: sorted Outputs plus sorted Retire plus
// the sorted window uninstalls (which, when absent, leave the digest unchanged).
func ComputeSetID(outputs []PlanOutput, retire []PlanRetire, uninstall ...PlanUninstall) string {
	o := append([]PlanOutput(nil), outputs...)
	sort.Slice(o, func(i, j int) bool {
		if o[i].WorkKey != o[j].WorkKey {
			return o[i].WorkKey < o[j].WorkKey
		}
		return o[i].Epoch < o[j].Epoch
	})
	r := append([]PlanRetire(nil), retire...)
	sort.Slice(r, func(i, j int) bool { return refLess(r[i].Ref, r[j].Ref) })
	u := append([]PlanUninstall(nil), uninstall...)
	sort.Slice(u, func(i, j int) bool { return uninstallLess(u[i], u[j]) })
	return domainDigest("apply-set/1", setIDInput{nz(o), nz(r), u})
}

// Canonical returns a deep-enough copy with every set sorted by its explicit key, Members in
// topological order (ties by Key) and times in UTC. SHA256 hashes this form, so the caller's
// slice order does not matter. A dependency cycle leaves the affected members at the end in
// Key order; Validate reports it.
func (p ApplyPlan) Canonical() ApplyPlan {
	c := p
	c.Outputs = append([]PlanOutput(nil), p.Outputs...)
	sort.Slice(c.Outputs, func(i, j int) bool {
		if c.Outputs[i].WorkKey != c.Outputs[j].WorkKey {
			return c.Outputs[i].WorkKey < c.Outputs[j].WorkKey
		}
		return c.Outputs[i].Epoch < c.Outputs[j].Epoch
	})
	c.Retire = append([]PlanRetire(nil), p.Retire...)
	sort.Slice(c.Retire, func(i, j int) bool { return refLess(c.Retire[i].Ref, c.Retire[j].Ref) })
	c.Uninstall = append([]PlanUninstall(nil), p.Uninstall...)
	sort.Slice(c.Uninstall, func(i, j int) bool { return uninstallLess(c.Uninstall[i], c.Uninstall[j]) })
	c.Sources = append([]PlanSource(nil), p.Sources...)
	sort.Slice(c.Sources, func(i, j int) bool { return c.Sources[i].ConversationID < c.Sources[j].ConversationID })
	ms := make([]PlanMember, len(p.Members))
	for i, m := range p.Members {
		m.SupersedesKeys = append([]MemberKey(nil), m.SupersedesKeys...)
		sort.Slice(m.SupersedesKeys, func(a, b int) bool { return m.SupersedesKeys[a].Less(m.SupersedesKeys[b]) })
		m.Write = canonicalPlanWrite(m.Write)
		ms[i] = m
	}
	c.Members = topoMembers(ms)
	c.Outputs, c.Retire, c.Sources = nz(c.Outputs), nz(c.Retire), nz(c.Sources)
	return c
}

func canonicalPlanWrite(w BeliefWrite) BeliefWrite {
	for _, t := range []**time.Time{&w.ValidFrom, &w.ValidUntil, &w.OccurredAt} {
		if *t != nil {
			u := (**t).UTC()
			*t = &u
		}
	}
	return w
}

func topoMembers(ms []PlanMember) []PlanMember {
	sort.Slice(ms, func(i, j int) bool { return ms[i].Key.Less(ms[j].Key) })
	placed := make(map[MemberKey]bool, len(ms))
	out := make([]PlanMember, 0, len(ms))
	rest := ms
	for len(rest) > 0 {
		pick := -1
		for i, m := range rest { // rest is in Key order, so the first ready member is the smallest
			ready := true
			for _, d := range m.SupersedesKeys {
				if !placed[d] {
					ready = false
					break
				}
			}
			if ready {
				pick = i
				break
			}
		}
		if pick < 0 {
			return append(out, rest...)
		}
		out = append(out, rest[pick])
		placed[rest[pick].Key] = true
		rest = append(append([]PlanMember(nil), rest[:pick]...), rest[pick+1:]...)
	}
	return out
}

// SHA256 is PlanSHA256: "apply-plan/1" over the canonical form.
func (p ApplyPlan) SHA256() string { return domainDigest(ApplyPlanVersion, p.Canonical()) }

// Validate checks the structure of a plan (after canonicalization).
func (p ApplyPlan) Validate() error {
	if p.Version != ApplyPlanVersion {
		return invalid("apply plan: version %q", p.Version)
	}
	switch p.Kind {
	case PlanItem, PlanGroup, PlanReplacement:
	default:
		return invalid("apply plan: kind %q", p.Kind)
	}
	if p.SpaceID == "" || p.Principal == "" || !isHex64(p.ConfigID) {
		return invalid("apply plan: space, principal and config id are required")
	}
	c := p.Canonical()
	owner := map[WorkEpoch]bool{}
	for i, o := range c.Outputs {
		if err := (WorkEpoch{o.WorkKey, o.Epoch}).Validate(); err != nil {
			return err
		}
		if !isHex64(o.OutputSHA256) {
			return invalid("apply plan: output %d has no output sha", i)
		}
		if owner[WorkEpoch{o.WorkKey, o.Epoch}] {
			return invalid("apply plan: duplicate output %d", i)
		}
		owner[WorkEpoch{o.WorkKey, o.Epoch}] = true
	}
	index := map[MemberKey]int{}
	for i, m := range c.Members {
		if err := m.Key.Validate(); err != nil {
			return err
		}
		if m.Key.Kind != MemberWrite {
			return invalid("apply plan: member %d is not a write", i)
		}
		if !owner[WorkEpoch{m.Key.WorkKey, m.Key.Epoch}] {
			return invalid("apply plan: member %d belongs to no plan output", i)
		}
		if _, dup := index[m.Key]; dup {
			return invalid("apply plan: duplicate member key")
		}
		index[m.Key] = i
		if m.Status != PlanStatusActive && m.Status != PlanStatusSuperseded {
			return invalid("apply plan: member status %q", m.Status)
		}
		w := m.Write
		if w.ID != "" || w.ExpectedRevision != 0 || w.RequestID != "" || len(w.Supersedes) != 0 || len(w.Acknowledges) != 0 {
			return invalid("apply plan: member write must be symbolic (no id, expected revision, request id, supersedes, acknowledges)")
		}
		if w.Status != m.Status || w.SpaceID != p.SpaceID {
			return invalid("apply plan: member write status or space differs from the plan")
		}
		if err := w.Validate(); err != nil {
			return err
		}
		if len(m.SupersedesKeys) > MaxSupersedes {
			return invalid("apply plan: too many supersedes keys")
		}
	}
	superseded := map[MemberKey]bool{}
	for i, m := range c.Members {
		for _, d := range m.SupersedesKeys {
			j, ok := index[d]
			if !ok || d.WorkKey != m.Key.WorkKey || d.Epoch != m.Key.Epoch || d.Kind != MemberWrite {
				return invalid("apply plan: member %d supersedes a key outside its own work epoch", i)
			}
			if j >= i {
				return invalid("apply plan: member %d supersedes a later member or itself (cycle)", i)
			}
			superseded[d] = true
		}
	}
	for _, m := range c.Members {
		if m.Status == PlanStatusSuperseded && !superseded[m.Key] {
			return invalid("apply plan: born-superseded member without a successor")
		}
	}
	retired := map[MemoryRef]bool{}
	for _, r := range c.Retire {
		if err := validBeliefRef(r.Ref); err != nil {
			return err
		}
		if err := r.Key.Validate(); err != nil {
			return err
		}
		if r.Key.Kind != MemberRetire || r.Key.Local != RetireLocal(r.Ref) || r.ExpectedRevision < r.Ref.Revision {
			return invalid("apply plan: malformed retire entry")
		}
		if retired[r.Ref] {
			return invalid("apply plan: duplicate retire ref")
		}
		retired[r.Ref] = true
	}
	seenSrc := map[string]bool{}
	for _, s := range c.Sources {
		if s.ConversationID == "" || !isHex64(s.SourceDigest) || seenSrc[s.ConversationID] {
			return invalid("apply plan: malformed or duplicate source")
		}
		seenSrc[s.ConversationID] = true
	}
	uninstalled := map[WorkEpoch]bool{}
	for _, u := range c.Uninstall {
		if err := u.WorkEpoch().Validate(); err != nil {
			return err
		}
		if !seenSrc[u.ConversationID] || u.WindowKey == "" || owner[u.WorkEpoch()] || uninstalled[u.WorkEpoch()] {
			return invalid("apply plan: malformed, duplicate or unsourced uninstall")
		}
		if !isHex64(u.ConfigID) || u.WorkKey != WorkKey(c.SpaceID, c.Principal, u.ConversationID, WindowKey(u.WindowKey), ConfigID(u.ConfigID)) {
			return invalid("apply plan: uninstall needs the old config id and its work key does not belong to its conversation and window")
		}
		for o := range owner {
			if o.WorkKey == u.WorkKey {
				return invalid("apply plan: a work cannot be both installed and uninstalled by one plan")
			}
		}
		uninstalled[u.WorkEpoch()] = true
	}
	switch p.Kind {
	case PlanItem, PlanGroup:
		if len(c.Uninstall) != 0 {
			return invalid("apply plan: item and group plans uninstall nothing")
		}
		if len(c.Retire) != 0 || p.OwnershipVersion != 0 || p.SetID != "" {
			return invalid("apply plan: item and group plans carry no retire, ownership version or set id")
		}
		if len(c.Outputs) != 1 || len(c.Members) == 0 {
			return invalid("apply plan: item and group plans consume one output and write at least one member")
		}
		if p.Kind == PlanItem && (len(c.Members) != 1 || len(c.Members[0].SupersedesKeys) != 0) {
			return invalid("apply plan: an item plan is exactly one independent write")
		}
		if p.Kind == PlanGroup && len(c.Members) < 2 {
			return invalid("apply plan: a group plan has at least two members")
		}
	case PlanReplacement:
		if len(c.Outputs) == 0 && len(c.Retire) == 0 && len(c.Uninstall) == 0 {
			return invalid("apply plan: a replacement without outputs must retire or uninstall something")
		}
		if p.OwnershipVersion < 0 || p.SetID != ComputeSetID(c.Outputs, c.Retire, c.Uninstall...) {
			return invalid("apply plan: set id does not match outputs and retire")
		}
		if len(c.Sources) == 0 {
			return invalid("apply plan: a replacement needs its sources")
		}
	}
	if len(c.Members)+len(c.Retire) > MaxReplacementWrites {
		return invalid("apply plan: more than %d canonical writes", MaxReplacementWrites)
	}
	return nil
}

type applyIDInput struct {
	PlanSHA256 string `json:"plan_sha256"`
}

// ApplyID is sha256("extraction-apply/2" || PlanSHA256): epoch, outputs, retire and sources
// are already inside the plan; no derived ID can reach the plan, so there is no cycle.
func ApplyID(p ApplyPlan) string { return domainDigest("extraction-apply/2", applyIDInput{p.SHA256()}) }

type requestIDInput struct {
	ApplyID string    `json:"apply_id"`
	Key     MemberKey `json:"key"`
}

// RequestID is "xa2:" + sha256("extraction-request/2", applyID, key): 68 bytes <= 256.
func RequestID(applyID string, k MemberKey) string {
	return "xa2:" + domainDigest("extraction-request/2", requestIDInput{applyID, k})
}

// Materialize turns a plan into the BeliefWrites a service would store, in plan order, with
// RequestID from the ApplyID. Supersedes refs of born-superseded groups are filled by the
// service inside the transaction (they need the refs of earlier members); here they stay empty.
func (p ApplyPlan) Materialize() ([]BeliefWrite, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	c := p.Canonical()
	id := ApplyID(c)
	out := make([]BeliefWrite, 0, len(c.Members))
	for _, m := range c.Members {
		w := m.Write
		w.RequestID = RequestID(id, m.Key)
		out = append(out, w)
	}
	return out, nil
}

// ApplyFence is the execution ownership of one persisted apply; monotonic per apply/set.
type ApplyFence struct {
	ApplyID  string `json:"apply_id"`
	ClaimSeq int64  `json:"claim_seq"`
}

// WorkFence records dispatch ownership of one output for audit only; it is in no plan, apply
// ID or guard.
type WorkFence struct {
	WorkKey  string `json:"work_key"`
	Epoch    int64  `json:"epoch"`
	ClaimSeq int64  `json:"claim_seq"`
}

type workFencesInput struct {
	Fences []WorkFence `json:"fences"`
}

// WorkFencesSHA256 hashes a sorted fence list under "apply-work-fences/1". The caller passes
// the list sorted by (WorkKey, Epoch); CheckWorkFences verifies order and coverage.
func WorkFencesSHA256(fs []WorkFence) string {
	return domainDigest("apply-work-fences/1", workFencesInput{nz(fs)})
}

// CheckWorkFences verifies that fs is sorted by (WorkKey, Epoch) and covers outputs exactly
// once each.
func CheckWorkFences(fs []WorkFence, outputs []PlanOutput) error {
	if len(fs) != len(outputs) {
		return invalid("work fences: %d fences for %d outputs", len(fs), len(outputs))
	}
	want := map[WorkEpoch]bool{}
	for _, o := range outputs {
		want[WorkEpoch{o.WorkKey, o.Epoch}] = true
	}
	for i, f := range fs {
		if i > 0 {
			p := fs[i-1]
			if p.WorkKey > f.WorkKey || p.WorkKey == f.WorkKey && p.Epoch >= f.Epoch {
				return invalid("work fences: not strictly sorted by (work key, epoch)")
			}
		}
		if f.ClaimSeq < 1 || !want[WorkEpoch{f.WorkKey, f.Epoch}] {
			return invalid("work fences: fence %d covers no output or has no claim", i)
		}
		delete(want, WorkEpoch{f.WorkKey, f.Epoch})
	}
	return nil
}

// ---------------------------------------------------------------------------
// replacement dispatch view (§4.3)

// ReactivationProof is what storage proves about an archived window; PlanReplacement only
// checks the fields.
type ReactivationProof struct {
	SeedFrom                                                                   WorkEpoch
	ApplyID, OutputSHA256                                                      string
	ArchivedByReplacement, NoLaterMovement, SameInputs, DependenciesAuthorized bool
}

// Proven reports whether every condition of a seeded reactivation holds.
func (p ReactivationProof) Proven() bool {
	return p.SeedFrom.Validate() == nil && isHex64(p.ApplyID) && isHex64(p.OutputSHA256) &&
		p.ArchivedByReplacement && p.NoLaterMovement && p.SameInputs && p.DependenciesAuthorized
}

// WorkView is what the store knows about one work for planning. Install is "" when nothing
// is installed.
type WorkView struct {
	Epoch    int64
	Output   WorkState
	Install  string
	Complete bool
	Selected bool
	Mapped   bool
	// Mapping results (valid when Mapped): Writes new canonical writes of the output;
	// MappingFailures rejected items; AllRejected a non-empty output whose items were all
	// rejected; GroupForcedCandidate a born-superseded group known to end non-active.
	Writes               int
	MappingFailures      int
	AllRejected          bool
	GroupForcedCandidate bool
	// SizeBytes is the UTF-8 size this work adds to Plan+Guard (+ Retire bodies for a retired
	// work); SizeKnown false means unknown.
	SizeBytes    int64
	SizeKnown    bool
	Reactivation *ReactivationProof
	// SeededFrom/SeededOutputSHA256 are the store's recorded provenance of this Epoch when it
	// was seeded by a reactivation: the archived WorkEpoch and its output digest. Without a
	// match to Reactivation.SeedFrom/OutputSHA256 a later epoch is not a verified seed.
	SeededFrom         *WorkEpoch
	SeededOutputSHA256 string
}

// ---------------------------------------------------------------------------
// guards (§6.2)

// GuardSource is one source revision captured by a guard.
type GuardSource struct {
	EventID    string   `json:"event_id"`
	Revision   int64    `json:"revision"`
	PartSHA256 []string `json:"part_sha256"` // by PartIndex
}

// JobGuard is the immutable per-(WorkKey, Epoch) capture.
type JobGuard struct {
	SpaceID         string        `json:"space_id"`
	Principal       string        `json:"principal"`
	ConversationID  string        `json:"conversation_id"`
	WorkKey         string        `json:"work_key"`
	Epoch           int64         `json:"epoch"`
	SourceDigest    string        `json:"source_digest"`
	WindowSetDigest string        `json:"window_set_digest"`
	WindowKey       WindowKey     `json:"window_key"`
	ProbeSHA256     string        `json:"probe_sha256"`
	ActiveLeaf      string        `json:"active_leaf"`
	Sources         []GuardSource `json:"sources"`
	CorrectionsSeen []string      `json:"corrections_seen"`
	// Watermarks are audit only and never a check condition; they are not hashed.
	CorpusWM  int64 `json:"-"`
	ControlWM int64 `json:"-"`
	MemoryWM  int64 `json:"-"`
}

func (g JobGuard) canonical() JobGuard {
	srcs := make([]GuardSource, len(g.Sources))
	for i, s := range g.Sources {
		s.PartSHA256 = nz(s.PartSHA256)
		srcs[i] = s
	}
	g.Sources = srcs // window order is semantic (path order); kept
	cs := append([]string(nil), g.CorrectionsSeen...)
	sort.Strings(cs)
	g.CorrectionsSeen = nz(cs)
	return g
}

// SHA256 is the "job-guard/1" digest.
func (g JobGuard) SHA256() string { return domainDigest("job-guard/1", g.canonical()) }

// OwnedCAS names an owned belief revision and the head the writer expects.
type OwnedCAS struct {
	Ref              MemoryRef `json:"ref"`
	ExpectedRevision int64     `json:"expected_revision"`
}

// SourceConfirm is an authoritative source status for a set guard.
type SourceConfirm struct {
	ConversationID string     `json:"conversation_id"`
	SourceDigest   string     `json:"source_digest"`
	Status         ReadStatus `json:"status"` // ok|gone|tombstoned; denied and unavailable never make a guard
}

// SetGuard is the set/ownership/source guard, mandatory for every replacement incl. retire-only.
type SetGuard struct {
	SpaceID          string          `json:"space_id"`
	Principal        string          `json:"principal"`
	ConfigID         string          `json:"config_id"`
	SetID            string          `json:"set_id"`
	Sources          []SourceConfirm `json:"sources"`
	OwnershipVersion int64           `json:"ownership_version"`
	Retire           []OwnedCAS      `json:"retire"`
	// Uninstall is the exact set of window installations retired (omitted when empty).
	Uninstall []WorkEpoch `json:"uninstall,omitempty"`
}

func (g SetGuard) canonical() SetGuard {
	s := append([]SourceConfirm(nil), g.Sources...)
	sort.Slice(s, func(i, j int) bool { return s[i].ConversationID < s[j].ConversationID })
	r := append([]OwnedCAS(nil), g.Retire...)
	sort.Slice(r, func(i, j int) bool { return refLess(r[i].Ref, r[j].Ref) })
	g.Sources, g.Retire = nz(s), nz(r)
	u := append([]WorkEpoch(nil), g.Uninstall...)
	sort.Slice(u, func(i, j int) bool {
		if u[i].WorkKey != u[j].WorkKey {
			return u[i].WorkKey < u[j].WorkKey
		}
		return u[i].Epoch < u[j].Epoch
	})
	g.Uninstall = u
	return g
}

// SHA256 is the "set-guard/1" digest.
func (g SetGuard) SHA256() string { return domainDigest("set-guard/1", g.canonical()) }

// Validate rejects an unusable set guard: an empty source list or a denied/unavailable
// confirmation never permits archiving.
func (g SetGuard) Validate() error {
	if g.SpaceID == "" || g.Principal == "" || !isHex64(g.ConfigID) || g.OwnershipVersion < 0 {
		return invalid("set guard: space, principal, config id and ownership version are required")
	}
	if len(g.Sources) == 0 {
		return invalid("set guard: an empty source list does not permit archiving")
	}
	seen := map[string]bool{}
	for _, s := range g.Sources {
		if s.ConversationID == "" || seen[s.ConversationID] {
			return invalid("set guard: empty or duplicate source")
		}
		seen[s.ConversationID] = true
		switch s.Status {
		case ReadOK, ReadGone, ReadTombstoned:
		default:
			return invalid("set guard: source status %q cannot be guarded", s.Status)
		}
		if s.Status == ReadOK && !isHex64(s.SourceDigest) {
			return invalid("set guard: an ok source needs its digest")
		}
	}
	for _, u := range g.Uninstall {
		if err := u.Validate(); err != nil {
			return err
		}
	}
	for _, r := range g.Retire {
		if err := validBeliefRef(r.Ref); err != nil {
			return err
		}
		if r.ExpectedRevision < r.Ref.Revision {
			return invalid("set guard: expected head below the owned revision")
		}
	}
	return nil
}

// ApplyGuard is the only guard form ApplyGuarded sees.
type ApplyGuard struct {
	Parts []JobGuard `json:"parts"` // one per PlanOutput; empty for retire-only
	Set   SetGuard   `json:"set"`   // mandatory for every plan with a Set (replacement), even with empty Parts
}

// SHA256 is the "apply-guard/1" digest over parts (sorted by WorkKey, Epoch) and the set guard.
func (g ApplyGuard) SHA256() string {
	ps := make([]JobGuard, len(g.Parts))
	for i, p := range g.Parts {
		ps[i] = p.canonical()
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].WorkKey != ps[j].WorkKey {
			return ps[i].WorkKey < ps[j].WorkKey
		}
		return ps[i].Epoch < ps[j].Epoch
	})
	return domainDigest("apply-guard/1", ApplyGuard{nz(ps), g.Set.canonical()})
}

// CheckCompatible verifies that the guard covers the plan exactly: the set guard matches the
// plan's identity and ownership version; its source confirmations cover exactly the plan's
// conversations with the plan's digests; every part is bound to one plan conversation (whose
// confirmation must be ok: a gone or tombstoned source authorizes retirement only, never a
// new output), to the work key recomputed from that conversation and window, and to the plan
// configuration; retire CAS entries and uninstalls match the plan exactly. It does not replace
// the transactional comparison with persisted authority.
func (g ApplyGuard) CheckCompatible(p ApplyPlan) error {
	if err := g.Set.Validate(); err != nil {
		return err
	}
	stale := func() error { return &StaleError{Reason: ReasonHeldGuardIncompatible} }
	c := p.Canonical()
	if g.Set.SpaceID != c.SpaceID || g.Set.Principal != c.Principal || g.Set.ConfigID != c.ConfigID ||
		g.Set.SetID != c.SetID || g.Set.OwnershipVersion != c.OwnershipVersion {
		return stale()
	}
	// exact source coverage
	if len(g.Set.Sources) != len(c.Sources) {
		return stale()
	}
	digest := map[string]string{}
	status := map[string]ReadStatus{}
	for _, s := range c.Sources {
		digest[s.ConversationID] = s.SourceDigest
	}
	for _, s := range g.Set.Sources {
		d, ok := digest[s.ConversationID]
		if !ok || (s.Status == ReadOK || s.SourceDigest != "") && s.SourceDigest != d {
			return stale()
		}
		status[s.ConversationID] = s.Status
	}
	if len(g.Parts) != len(c.Outputs) {
		return stale()
	}
	parts := append([]JobGuard(nil), g.Parts...)
	sort.Slice(parts, func(i, j int) bool {
		if parts[i].WorkKey != parts[j].WorkKey {
			return parts[i].WorkKey < parts[j].WorkKey
		}
		return parts[i].Epoch < parts[j].Epoch
	})
	for i, o := range c.Outputs {
		pt := parts[i]
		if pt.WorkKey != o.WorkKey || pt.Epoch != o.Epoch || pt.SpaceID != c.SpaceID || pt.Principal != c.Principal {
			return stale()
		}
		d, ok := digest[pt.ConversationID]
		if !ok || pt.SourceDigest != d || status[pt.ConversationID] != ReadOK || pt.WindowSetDigest == "" ||
			pt.WorkKey != WorkKey(c.SpaceID, c.Principal, pt.ConversationID, pt.WindowKey, c.ConfigID) {
			return stale()
		}
	}
	retire := map[OwnedCAS]bool{}
	for _, r := range g.Set.Retire {
		retire[r] = true
	}
	if len(g.Set.Retire) != len(c.Retire) || len(retire) != len(c.Retire) {
		return stale()
	}
	for _, r := range c.Retire {
		if !retire[OwnedCAS{r.Ref, r.ExpectedRevision}] {
			return stale()
		}
	}
	if len(g.Set.Uninstall) != len(c.Uninstall) {
		return stale()
	}
	un := map[WorkEpoch]bool{}
	for _, u := range g.Set.Uninstall {
		un[u] = true
	}
	for _, u := range c.Uninstall {
		if !un[u.WorkEpoch()] {
			return stale()
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// store records (semantics in RFC-014 §3.3, §5.3, §9)

// BudgetLimits are the caps of a job; the sum is taken over the whole LedgerID. A nil cap means
// "this dimension is not limited"; zero and negative caps are invalid (zero never means
// unlimited). MaxCallsPerWork is mandatory and positive.
type BudgetLimits struct {
	Mode               string `json:"mode"` // subscription|metered
	MaxCalls           *int64 `json:"max_calls,omitempty"`
	MaxMeteredPico     *int64 `json:"max_metered_pico,omitempty"`
	MaxUnknownAttempts *int64 `json:"max_unknown_attempts,omitempty"`
	MaxCallsPerWork    int    `json:"max_calls_per_work"`
}

// Cap returns a pointer to v, for building BudgetLimits literals.
func Cap(v int64) *int64 { return &v }

func capEq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Equal compares two policies by value (nil only equals nil).
func (l BudgetLimits) Equal(o BudgetLimits) bool {
	return l.Mode == o.Mode && l.MaxCallsPerWork == o.MaxCallsPerWork &&
		capEq(l.MaxCalls, o.MaxCalls) && capEq(l.MaxMeteredPico, o.MaxMeteredPico) && capEq(l.MaxUnknownAttempts, o.MaxUnknownAttempts)
}

// Budget modes.
const (
	BudgetSubscription = "subscription"
	BudgetMetered      = "metered"
)

// Validate checks the mode rules: a present cap must be positive; subscription requires a call
// cap and cannot enforce a USD cap; metered requires a USD cap and cannot enforce a call cap.
func (l BudgetLimits) Validate() error {
	if l.MaxCallsPerWork <= 0 {
		return invalid("budget: max_calls_per_work must be positive")
	}
	for _, c := range []*int64{l.MaxCalls, l.MaxMeteredPico, l.MaxUnknownAttempts} {
		if c != nil && *c <= 0 {
			return invalid("budget: a present cap must be positive (omit it for unlimited)")
		}
	}
	switch l.Mode {
	case BudgetSubscription:
		if l.MaxCalls == nil || l.MaxMeteredPico != nil {
			return invalid("budget: subscription needs max_calls and cannot enforce max_metered_pico")
		}
	case BudgetMetered:
		if l.MaxMeteredPico == nil || l.MaxCalls != nil {
			return invalid("budget: metered needs max_metered_pico and cannot enforce max_calls")
		}
	default:
		return invalid("budget: mode %q", l.Mode)
	}
	return nil
}

// LedgerTotals are the three separate streams (never mixed) summed over one LedgerID.
type LedgerTotals struct {
	SubscriptionCalls   int64 `json:"subscription_calls"`
	MeteredPicoUSD      int64 `json:"metered_pico_usd"`      // known cost only
	UnknownAttempts     int64 `json:"unknown_attempts"`      // lower bound, not a sum of cost
	OpenReservedPico    int64 `json:"open_reserved_pico"`    // reserves without settle
	UnknownReservedPico int64 `json:"unknown_reserved_pico"` // never released automatically
}

// JobQueue is an operational snapshot. Eligibility means no attempt or selected
// result in the current work epoch; source freshness and result quality are not checked.
type JobQueue struct {
	JobID           string       `json:"job_id"`
	SpaceID         string       `json:"space_id"`
	LedgerID        string       `json:"ledger_id"`
	WorkWindows     int64        `json:"work_windows"`
	EligibleWindows int64        `json:"eligible_windows"`
	Ledger          LedgerTotals `json:"ledger"`
}

// Admit is the pure admission rule: "" admits one more call, otherwise the reason. A metered
// job without a known price fails closed (budget_unknown); a subscription job needs no price.
// Unknown reserves stay counted against the metered cap and unknown attempts against their cap.
func (l BudgetLimits) Admit(t LedgerTotals, callsOnThisWork int, priceKnown bool, reservePico int64) ReasonCode {
	if l.Validate() != nil || reservePico < 0 || callsOnThisWork < 0 || t.SubscriptionCalls < 0 || t.MeteredPicoUSD < 0 ||
		t.UnknownAttempts < 0 || t.OpenReservedPico < 0 || t.UnknownReservedPico < 0 {
		return ReasonBudgetUnknown
	}
	if l.Mode == BudgetMetered && !priceKnown {
		return ReasonBudgetUnknown
	}
	if callsOnThisWork >= l.MaxCallsPerWork {
		return ReasonBudgetExhausted
	}
	if l.MaxCalls != nil && t.SubscriptionCalls >= *l.MaxCalls { // spent+1 > cap without overflow
		return ReasonBudgetExhausted
	}
	if l.MaxUnknownAttempts != nil && t.UnknownAttempts >= *l.MaxUnknownAttempts {
		return ReasonBudgetExhausted
	}
	if l.Mode == BudgetMetered {
		used := t.MeteredPicoUSD
		for _, n := range []int64{t.OpenReservedPico, t.UnknownReservedPico, reservePico} {
			if n > *l.MaxMeteredPico-used { // saturating: used+n > cap, never wraps (all operands >= 0)
				return ReasonBudgetExhausted
			}
			used += n
		}
	}
	return ""
}

// LedgerEntry is one append-only ledger row.
type LedgerEntry struct {
	LedgerID, JobID, AttemptID, PriceTableID string
	Kind                                     string // reserve|settle|unknown|reconcile
	SubscriptionCalls                        int64
	MeteredPicoUSD                           *int64
	ReservedPicoUSD                          int64
	UnknownUSD                               bool
	Usage                                    runner.Usage
}

// Ledger entry kinds.
const (
	LedgerReserve   = "reserve"
	LedgerSettle    = "settle"
	LedgerUnknown   = "unknown"
	LedgerReconcile = "reconcile"
)

// ReconcileRequest is the operator decision on an unknown attempt.
type ReconcileRequest struct {
	OperationID         string // stable idempotency key; identical repeat is a replay, a different decision under it a conflict
	LedgerID, AttemptID string
	ExpectedKind        string // expected last state of the attempt (CAS), usually unknown
	ExpectedSeq         int64
	Decision            string // known_cost|no_call|still_unknown
	MeteredPicoUSD      *int64
	SubscriptionCalls   int64
	Evidence, Reason    string
}

// Reconcile decisions.
const (
	ReconcileKnownCost    = "known_cost"
	ReconcileNoCall       = "no_call"
	ReconcileStillUnknown = "still_unknown"
)

// Validate checks the request shape.
func (r ReconcileRequest) Validate() error {
	if r.OperationID == "" || r.LedgerID == "" || r.AttemptID == "" || r.ExpectedKind == "" || r.ExpectedSeq < 1 {
		return invalid("reconcile: operation id, ledger, attempt, expected kind and seq are required")
	}
	if r.Reason == "" {
		return invalid("reconcile: a reason is required")
	}
	if r.SubscriptionCalls < 0 {
		return invalid("reconcile: negative calls")
	}
	switch r.Decision {
	case ReconcileKnownCost:
		if r.MeteredPicoUSD == nil || *r.MeteredPicoUSD < 0 {
			return invalid("reconcile: known_cost needs a non-negative cost")
		}
	case ReconcileNoCall:
		if r.MeteredPicoUSD != nil && *r.MeteredPicoUSD != 0 || r.SubscriptionCalls != 0 {
			return invalid("reconcile: no_call carries no cost or calls")
		}
	case ReconcileStillUnknown:
		if r.MeteredPicoUSD != nil {
			return invalid("reconcile: still_unknown carries no cost")
		}
	default:
		return invalid("reconcile: decision %q", r.Decision)
	}
	return nil
}

// ReconcileResult reports the appended row.
type ReconcileResult struct {
	Seq      int64
	Replayed bool
}

// SelectedOutput is the model-level envelope of a selected output; the extraction layer
// decodes and validates Bytes (storage never imports extraction).
type SelectedOutput struct {
	WorkEpoch
	AttemptID, OutputSHA256, SchemaVersion string
	Bytes                                  []byte
}

// Verify checks that Bytes hash to OutputSHA256.
func (s SelectedOutput) Verify() error {
	sum := sha256.Sum256(s.Bytes)
	if err := s.WorkEpoch.Validate(); err != nil {
		return err
	}
	if hex.EncodeToString(sum[:]) != s.OutputSHA256 {
		return invalid("selected output: bytes do not match the output sha")
	}
	return nil
}

// JobSpec asks the store for a job: one `extract run`.
type JobSpec struct {
	SpaceID, Principal string
	Config             ExtractionConfig
	ConfigID           string
	Scope              []string // conversation ids in scope; sorted by the store
	LedgerID           string
	PriceTableID       string
	Budget             BudgetLimits
	ApplyEnabled       bool // replacement policy flag; not part of ConfigID
}

// Validate checks that the ids agree with the config and the budget is usable.
func (j JobSpec) Validate() error {
	if j.SpaceID == "" || j.Principal == "" || j.LedgerID == "" {
		return invalid("job spec: space, principal and ledger id are required")
	}
	if err := j.Config.Validate(); err != nil {
		return err
	}
	if j.ConfigID != j.Config.ID() {
		return invalid("job spec: config id does not match the config")
	}
	if err := j.Budget.Validate(); err != nil {
		return err
	}
	if j.Budget.Mode == BudgetMetered && j.PriceTableID == "" {
		return invalid("job spec: metered budget needs a price table id")
	}
	return nil
}

// JobRecord is a stored job shell.
type JobRecord struct {
	ID string
	JobSpec
	State          string
	LeaseOwner     string
	LeaseExpiresAt time.Time
	CreatedAt      time.Time
}

// WorkSpec asks the store for a work (coalesced by WorkKey).
type WorkSpec struct {
	WorkKey        string
	SpaceID        string
	Principal      string
	ConversationID string
	WindowKey      WindowKey
	ConfigID       string
	Ordinal        int
}

// Validate checks that WorkKey is the derivation of the other fields.
func (w WorkSpec) Validate() error {
	if w.WorkKey != WorkKey(w.SpaceID, w.Principal, w.ConversationID, w.WindowKey, w.ConfigID) {
		return invalid("work spec: work key does not match space, principal, conversation, window and config")
	}
	return nil
}

// WorkRecord is a stored work with its current epoch state.
type WorkRecord struct {
	WorkSpec
	CurrentEpoch int64
	State        WorkState
	Reason       ReasonCode
	SetID        string
}

// AdmitRequest asks for admission, reservation, attempt intent and claim in one transaction.
type AdmitRequest struct {
	WorkEpoch
	AttemptID      string
	Fingerprint    string // runner fingerprint, audited and compared on resume
	ReservePicoUSD int64
	Guard          JobGuard
}

// ClaimToken is the dispatch fence: extraction_epochs.claim_seq, monotonic per epoch. It
// authorizes Finish/Select of one (WorkKey, Epoch) and nothing else.
type ClaimToken int64

// AttemptRecord is one dispatch.
type AttemptRecord struct {
	ID    string
	JobID string
	WorkEpoch
	N           int
	Fingerprint string
	Status      string // intent|queued|started|ok|failed|cancelled|unknown
	ErrorCode   string
	OutputSHA   string
	Accepted    bool
	Disposition string
	Usage       runner.Usage
}

// Claim is the result of AdmitAndClaim.
type Claim struct {
	Attempt AttemptRecord
	Token   ClaimToken
}

// AttemptResult settles an attempt.
type AttemptResult struct {
	AttemptID string
	Status    string // ok|failed|cancelled|unknown
	ErrorCode string
	OutputSHA string
	Usage     runner.Usage
	Cost      *int64 // metered pico USD when known
}

// ArtifactRoot links an artifact to the thing that authorizes reading it.
type ArtifactRoot struct {
	Kind string // epoch|attempt|apply|manifest|source_event
	ID   string
}

// ArtifactBlob is an immutable, content-addressed derived body (output, plan, guard, manifest).
type ArtifactBlob struct {
	SHA256, SpaceID, Principal, Kind string
	Body                             []byte
	// SourceDeps is the FULL conjunctive (AND) set of source dependencies; deleting any one
	// tombstones the body and reading checks every one.
	SourceDeps []ArtifactRoot
}

type sourceDepsInput struct {
	Deps []ArtifactRoot `json:"deps"`
}

// SourceDepsSHA256 is the digest of the sorted dependency set ("artifact-source-deps/1").
func (a ArtifactBlob) SourceDepsSHA256() string {
	d := make([]ArtifactRoot, len(a.SourceDeps))
	copy(d, a.SourceDeps)
	sort.Slice(d, func(i, j int) bool {
		if d[i].Kind != d[j].Kind {
			return d[i].Kind < d[j].Kind
		}
		return d[i].ID < d[j].ID
	})
	type root struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	rs := make([]root, 0, len(d))
	for _, r := range d {
		rs = append(rs, root{r.Kind, r.ID})
	}
	return domainDigest("artifact-source-deps/1", struct {
		Deps []root `json:"deps"`
	}{rs})
}

// ApplyRecord is the durable intent of one apply, written before GuardedApplier is called.
type ApplyRecord struct {
	ApplyID, PlanSHA256, PlanArtifact string
	Principal, JobID                  string
	Kind                              string
	Guard                             ApplyGuard
	GuardSHA256, SetGuardSHA256       string
	WorkFences                        []WorkFence // sorted audit list
	WorkFencesSHA256                  string
	State                             string // intended|committed|stale|rejected|commit_unknown
	Outcome                           string // applied|empty_applied (commit marker)
	Reason                            ReasonCode
}

// ApplyOutcome is recorded after ApplyGuarded.
type ApplyOutcome struct {
	State   string
	Outcome string
	Reason  ReasonCode
}

// MemberReceipt pairs a plan member with the canonical write receipt.
type MemberReceipt struct {
	Key MemberKey
	BeliefReceipt
}

// GuardedApplyResult is the result of ApplyGuarded.
type GuardedApplyResult struct {
	Receipts []MemberReceipt
	Retired  []MemberReceipt
	Outcome  string // applied | empty_applied
	Replayed bool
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

// CanonicalJSON is the UTF-8 form that PlanSHA256 hashes (after its domain tag).
func (p ApplyPlan) CanonicalJSON() []byte { return canonicalJSON(p.Canonical()) }

// CanonicalJSON is the UTF-8 form that ApplyGuard.SHA256 hashes (after its domain tag).
func (g ApplyGuard) CanonicalJSON() []byte {
	ps := make([]JobGuard, len(g.Parts))
	for i, p := range g.Parts {
		ps[i] = p.canonical()
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].WorkKey != ps[j].WorkKey {
			return ps[i].WorkKey < ps[j].WorkKey
		}
		return ps[i].Epoch < ps[j].Epoch
	})
	return canonicalJSON(ApplyGuard{nz(ps), g.Set.canonical()})
}
