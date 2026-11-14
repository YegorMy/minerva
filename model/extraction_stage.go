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

// GuardSources derives the guard sources of a window: one entry per event in order, the part
// hashes indexed by part index ("" for parts of the event outside the window).
func GuardSources(w WindowRef) []GuardSource {
	var out []GuardSource
	for _, sl := range w.Slices {
		if n := len(out); n == 0 || out[n-1].EventID != sl.EventID {
			out = append(out, GuardSource{EventID: sl.EventID, Revision: sl.EventRevision})
		}
		g := &out[len(out)-1]
		for len(g.PartSHA256) <= sl.PartIndex {
			g.PartSHA256 = append(g.PartSHA256, "")
		}
		g.PartSHA256[sl.PartIndex] = sl.PartSHA256
	}
	return out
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

// RFC-014 P2.2b-b1 (storage): additive types, reason codes and stubs. See RFC-014-p2-2b-types.md
// section 5, which overrides sections 1-2 (no ProcessingFenceOf, no JobRecord.LeaseTerm, no
// FinalizeStale, no pending-finalize table, no ReasonSchemaInvalidPost/ReasonDispatchRefused).

// P2.2b reason codes.
const (
	ReasonUnsupportedMode     ReasonCode = "unsupported_mode"
	ReasonFinalizeUnconfirmed ReasonCode = "finalize_unconfirmed"
	ReasonBatchPending        ReasonCode = "batch_pending"
)

// ProcessingFence is the post-selection publication fence: the job lease term of one lease
// acquisition. It is issued only by AcquireProcessingLease; no getter returns a term.
type ProcessingFence struct {
	JobID     string
	Owner     string
	LeaseTerm int64
}

// ReasonCount is one sorted counter of a mapping record.
type ReasonCount struct {
	Reason ReasonCode
	N      int
}

// MapperID is digest(MappingVersion, ResolverVersion, TimePolicy) of the pinned config. It adds
// no field to ExtractionConfig, so ConfigID and WorkKey of existing work do not change.
func (c ExtractionConfig) MapperID() string {
	return domainDigest("extraction-mapper/1", struct {
		Mapping  string `json:"mapping_version"`
		Resolver string `json:"resolver_version"`
		Time     string `json:"time_policy"`
	}{c.MappingVersion, c.ResolverVersion, c.TimePolicy})
}

// MappingRecord is immutable; Currency is NOT part of it.
type MappingRecord struct {
	WorkEpoch
	OutputSHA256, MapperID, ConfigID, BodySHA256 string
	Outcome                                      string // extraction.OutputEmpty|OutputAllRejected|OutputMapped
	ItemsTotal, ItemsAccepted, ItemsRejected     int
	Counts, EvidenceCauses                       []ReasonCount // sorted
}

// SchemaInvalid is a non-mapping outcome of a window. OutputSHA256 != "" means it was rejected
// after its output had already been durably accepted.
type SchemaInvalid struct {
	WorkEpoch
	AttemptID, OutputSHA256 string
	Reason, Cause           ReasonCode
}

// OutcomeClass distinguishes every terminal and diagnostic state of a window; none of them means applied.
type OutcomeClass string

const (
	OutcomeNone          OutcomeClass = "" // nothing durable yet
	OutcomeInFlight      OutcomeClass = "in_flight"
	OutcomeFailed        OutcomeClass = "failed"
	OutcomeUnknown       OutcomeClass = "unknown"
	OutcomeCancelled     OutcomeClass = "cancelled"
	OutcomeSchemaInvalid OutcomeClass = "schema_invalid"
	OutcomeSelected      OutcomeClass = "selected" // selected, not mapped yet
	OutcomeEmpty         OutcomeClass = "empty"
	OutcomeAllRejected   OutcomeClass = "all_rejected"
	OutcomePartial       OutcomeClass = "partial" // mapped with some rejected items
	OutcomeMapped        OutcomeClass = "mapped"  // all items accepted
	OutcomeStale         OutcomeClass = "stale"   // derived on read from Currency
	OutcomeDenied        OutcomeClass = "denied"  // derived on read
	OutcomeUnavailable   OutcomeClass = "unavailable"
)

// WindowOutcome is the authorized read model of one window epoch.
type WindowOutcome struct {
	WorkEpoch
	Class                                       OutcomeClass
	Reason, Cause                               ReasonCode
	AttemptID, OutputSHA256, MapperID, ConfigID string
	Mapping                                     *MappingRecord
	Currency                                    ReasonCode // "" | guard_*; computed by RecheckCapture, never persisted
	BodyAvailable                               bool
}

// PendingFinalize identifies a result whose durable acceptance is unconfirmed. It lives in
// memory only (no table) and carries the price already computed under PriceTableID.
type PendingFinalize struct {
	WorkEpoch    WorkEpoch // the window this attempt belongs to; verified against the persisted attempt
	AttemptID    string
	Fence        ClaimToken
	Processing   ProcessingFence
	Result       AttemptResult
	Payload      []byte
	PriceTableID string
}
