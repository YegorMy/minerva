package model

import (
	"strconv"
)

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
