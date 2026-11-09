package model

// RFC-014 P2.2a (source / capture / durable observation): additive types and reason codes.
// Existing types keep their JSON and digests; in particular TimeBinding gains no field.

// P2.2a reason codes.
const (
	ReasonScanTooLarge     ReasonCode = "scan_too_large"
	ReasonImportUnsettled  ReasonCode = "import_unsettled"
	ReasonSourceUnproven   ReasonCode = "source_status_unproven"
	ReasonCaptureMismatch  ReasonCode = "capture_mismatch" // wire or window set does not match the authorized source
	ReasonBindingAmbiguous ReasonCode = "binding_ambiguous"
	ReasonStaleObservation ReasonCode = "stale_observation"
	ReasonSourceIncomplete ReasonCode = "source_incomplete" // the visible path cannot be assembled completely
)

// TimeBindingScope is the (kind, id) address of a binding. It is a helper view of the existing
// TimeBinding.ScopeKind/ScopeID fields, not a second persisted identity. For kind "source" the
// id is the conversation id.
type TimeBindingScope struct {
	Kind string
	ID   string
}

// Scope returns the address of the binding.
func (b TimeBinding) Scope() TimeBindingScope {
	return TimeBindingScope{Kind: b.ScopeKind, ID: b.ScopeID}
}

// ProbeScanLimits bound one scope scan; zero means the default, and the code has hard ceilings.
type ProbeScanLimits struct{ MaxConversations, MaxEvents int }

// Default and hard limits of ScanProbes.
const (
	DefaultScanConversations = 50_000
	DefaultScanEvents        = 2_000_000
	MaxScanConversations     = 200_000
	MaxScanEvents            = 8_000_000
)

// ProbeScan is the result of one consistent scan of a scope (one read snapshot).
type ProbeScan struct {
	SpaceID             string
	Probes              []ConversationProbe // sorted by ConversationID
	Complete            bool
	Reason              ReasonCode // "" | scan_too_large
	CorpusWM, ControlWM int64      // audit only
}

// ScanDiff compares a scan with the stored last-probe of the caller's known conversations.
type ScanDiff struct {
	New, Changed, Missing, Unsettled []string
	Unchanged                        int
}

// Observation is one authoritative read of a conversation with its monotonic sequence number.
type Observation struct {
	Manifest SourceManifest // no Windows; TimeBindingSHA256 and Zone come from the effective binding
	Status   ReadStatus
	Reason   ReasonCode
	Seq      int64 // issued for every status; floor >= MAX(observed_seq) of the caller
}

// WindowCapture is the exact input of one extraction call and its guard.
type WindowCapture struct {
	WorkEpoch
	ConfigID  string
	Window    WindowRef
	WindowSet []WindowRef // full ordered window set of the conversation (refs and ranges, no text)
	Guard     JobGuard    // CorrectionsSeen is overwritten by the store
	Input     []byte      // exact wire bytes; the store re-renders them from authorized source slices
}

// CaptureRef identifies a stored capture and the final guard the caller must admit with.
type CaptureRef struct {
	WorkEpoch
	Guard                    JobGuard
	GuardSHA256, InputSHA256 string
}

// CaptureCheck is the informational currency of a stored capture; it never authorizes a commit.
type CaptureCheck struct {
	WorkEpoch
	Current bool
	Reason  ReasonCode // "" | guard_*
}
