package model

import (
	"fmt"
	"math"

	"strings"
	"time"
	"unicode/utf8"
)

// RefKind names what a MemoryRef points at. Summary, context and entity kinds arrive
// later (M2/M3b) and are rejected for now.
type RefKind string

const (
	RefBelief     RefKind = "belief"
	RefCorrection RefKind = "correction"
)

// MemoryRef addresses one exact revision of a belief or a correction.
type MemoryRef struct {
	Kind     RefKind `json:"kind"`
	ID       string  `json:"id"`
	Revision int64   `json:"revision"` // exact revision, > 0; a correction is always 1
}

// Validate checks what can be known without storage.
func (r MemoryRef) Validate() error {
	switch r.Kind {
	case RefBelief, RefCorrection:
	default:
		return fmt.Errorf("memory ref: unknown kind %q: %w", r.Kind, ErrInvalid)
	}
	if r.ID == "" {
		return fmt.Errorf("memory ref: empty id: %w", ErrInvalid)
	}
	if r.Revision <= 0 {
		return fmt.Errorf("memory ref: revision must be positive: %w", ErrInvalid)
	}
	if r.Kind == RefCorrection && r.Revision != 1 {
		return fmt.Errorf("memory ref: a correction has only revision 1: %w", ErrInvalid)
	}
	return nil
}

// Basis says what a belief rests on.
type Basis string

const (
	BasisReported     Basis = "reported"
	BasisObserved     Basis = "observed"
	BasisInferred     Basis = "inferred"
	BasisUnsupported  Basis = "unsupported"
	BasisUnclassified Basis = "unclassified" // legacy migration only
)

// Attribution says whose claim the statement is.
type Attribution string

const (
	AttributionUser       Attribution = "user"
	AttributionAssistant  Attribution = "assistant" // the assistant said or advised it; not a fact about the owner
	AttributionThirdParty Attribution = "third_party"
	AttributionMixed      Attribution = "mixed"
	AttributionUnknown    Attribution = "unknown"
)

func (a Attribution) known() bool {
	switch a {
	case AttributionUser, AttributionAssistant, AttributionThirdParty, AttributionMixed, AttributionUnknown:
		return true
	}
	return false
}

// Belief statuses.
const (
	StatusCandidate  = "candidate"
	StatusActive     = "active"
	StatusDisputed   = "disputed"
	StatusSuperseded = "superseded"
	StatusRetracted  = "retracted"
	StatusCompleted  = "completed"
	StatusExpired    = "expired"
	StatusArchived   = "archived"
)

// Belief record kinds.
const (
	RecordFact        = "fact"
	RecordPreference  = "preference"
	RecordDecision    = "decision"
	RecordInstruction = "instruction"
	RecordCommitment  = "commitment"
	RecordPlan        = "plan"
	RecordEvent       = "event"
	RecordAdvice      = "advice"
	RecordNote        = "note"
)

func knownStatus(s string) bool {
	switch s {
	case StatusCandidate, StatusActive, StatusDisputed, StatusSuperseded, StatusRetracted,
		StatusCompleted, StatusExpired, StatusArchived:
		return true
	}
	return false
}

func knownRecordKind(s string) bool {
	switch s {
	case RecordFact, RecordPreference, RecordDecision, RecordInstruction, RecordCommitment,
		RecordPlan, RecordEvent, RecordAdvice, RecordNote:
		return true
	}
	return false
}

// Limits of belief and correction writes.
const (
	MaxStatementBytes = 64 << 10
	MaxRequestIDBytes = 256
	MaxEvidenceRefs   = 64
	MaxPremises       = 64
	MaxAcknowledges   = 64
	MaxSupersedes     = 16
	MaxHomeContexts   = 16
	MaxReasonBytes    = 4 << 10
	MaxScopeNoteBytes = 1 << 10
	MaxScopeEntities  = 64
	MaxRejectedBytes  = 4 << 10
	MaxCorrectedBytes = 64 << 10
	MaxAnchors        = 64
	MaxReviseWrites   = 64
	MaxTargets        = 64
	// MaxReviseStatementBytes bounds the sum of Statement bytes over all writes of one Revise.
	MaxReviseStatementBytes = 1 << 20
)

// Digest schemes of request receipts. Receipts of Remember, Revise and the legacy
// WriteMemory wrapper live in ONE namespace, (principal, request_id); the scheme names which
// canonical form the stored digest was computed over. The same key with the same scheme and
// digest replays the stored receipt; any other scheme or digest under that key is ErrConflict.
// legacy_memory_v1 is the pre-belief SHA-256 of the JSON MemoryWrite and must keep verifying
// old receipts after migration. This package defines the names only; digests are computed by
// storage.
const (
	DigestLegacyMemoryV1 = "legacy_memory_v1"
	DigestBeliefV1       = "belief_v1"
	DigestAgentNoteV1    = "agent_note_v1"
	DigestReviseV1       = "revise_v1"
)

// Scope limits where a belief holds. The zero Scope is unknown, never global.
type Scope struct {
	Entities []string `json:"entity_ids,omitempty"`
	Note     string   `json:"note,omitempty"`
	Global   bool     `json:"global,omitempty"`
}

func (s Scope) Validate() error {
	if s.Global && len(s.Entities) > 0 {
		return fmt.Errorf("scope: global with entities: %w", ErrInvalid)
	}
	if len(s.Entities) > MaxScopeEntities {
		return fmt.Errorf("scope: more than %d entities: %w", MaxScopeEntities, ErrInvalid)
	}
	for _, e := range s.Entities {
		if e == "" {
			return fmt.Errorf("scope: empty entity id: %w", ErrInvalid)
		}
	}
	if len(s.Note) > MaxScopeNoteBytes || !utf8.ValidString(s.Note) {
		return fmt.Errorf("scope: note over %d bytes or not UTF-8: %w", MaxScopeNoteBytes, ErrInvalid)
	}
	return nil
}

func (s Scope) equal(o Scope) bool {
	if s.Global != o.Global || s.Note != o.Note || len(s.Entities) != len(o.Entities) {
		return false
	}
	for i := range s.Entities {
		if s.Entities[i] != o.Entities[i] {
			return false
		}
	}
	return true
}

// TimePrecision says how exactly a belief time field is known. "" means no precision is
// claimed (legacy values; also a nil time, i.e. unknown). PrecisionDay encodes a calendar
// date as 00:00:00Z of that date: readers must show the date, never the instant.
type TimePrecision string

// Time precisions of P2. Month and year are not produced.
const (
	PrecisionInstant TimePrecision = "instant"
	PrecisionDay     TimePrecision = "day"
)

func (p TimePrecision) known() bool { return p == "" || p == PrecisionInstant || p == PrecisionDay }

// validTimePrecisions checks the invariant: a precision needs the matching time and a known value.
func validTimePrecisions(vf, vu, oc *time.Time, pvf, pvu, poc TimePrecision) error {
	for _, c := range []struct {
		name string
		t    *time.Time
		p    TimePrecision
	}{{"valid_from", vf, pvf}, {"valid_until", vu, pvu}, {"occurred_at", oc, poc}} {
		if !c.p.known() {
			return fmt.Errorf("belief write: unknown %s precision %q: %w", c.name, c.p, ErrInvalid)
		}
		if c.p != "" && c.t == nil {
			return fmt.Errorf("belief write: %s precision without a time: %w", c.name, ErrInvalid)
		}
	}
	return nil
}

// Belief is one revision of an agent-held statement with its support.
type Belief struct {
	ID            string           `json:"id"`
	SpaceID       string           `json:"space_id"`
	Revision      int64            `json:"revision"`
	Statement     string           `json:"statement"`
	StatementLang string           `json:"statement_lang,omitempty"` // BCP 47 or "" = unknown
	RecordKind    string           `json:"record_kind"`
	Attribution   Attribution      `json:"attribution"`
	Basis         Basis            `json:"basis"`
	Status        string           `json:"status"`
	Scope         Scope            `json:"scope"`
	Note          *NoteDetails     `json:"note,omitempty"`
	TaskLinks     *TaskLinkChanges `json:"task_links,omitempty"`
	HomeContexts  []string         `json:"home_context_ids,omitempty"`
	Evidence      []EvidenceRef    `json:"evidence,omitempty"`
	Premises      []MemoryRef      `json:"premises,omitempty"`   // beliefs only in M1a
	Supersedes    []MemoryRef      `json:"supersedes,omitempty"` // beliefs only
	ValidFrom     *time.Time       `json:"valid_from,omitempty"`
	ValidUntil    *time.Time       `json:"valid_until,omitempty"`
	OccurredAt    *time.Time       `json:"occurred_at,omitempty"`
	RecordedAt    time.Time        `json:"recorded_at"`
	// Time precisions are omitted when empty, so revisions without them keep their bytes.
	ValidFromPrecision  TimePrecision `json:"valid_from_precision,omitempty"`
	ValidUntilPrecision TimePrecision `json:"valid_until_precision,omitempty"`
	OccurredAtPrecision TimePrecision `json:"occurred_at_precision,omitempty"`
	Author              string        `json:"author"`               // from auth.Principal, never from a request
	Confidence          *float64      `json:"confidence,omitempty"` // the agent's note in [0,1], not a probability
	Reason              string        `json:"reason,omitempty"`
	Legacy              bool          `json:"legacy,omitempty"` // existing legacy memory, including rows migrated from memory_items
}

// BeliefWrite is what a writer states about a belief. Revision, RecordedAt, Author and
// Legacy are set by storage.
type BeliefWrite struct {
	InheritNoteTags  bool                 `json:"-"` // read current tags inside the write transaction for an omitted tag_ids
	InheritNoteHome  bool                 `json:"-"` // resolve an omitted agent-note context in the write transaction
	PlacementSource  *TaskSourceChoice    `json:"placement_source,omitempty"`
	Transition       *TaskTransitionWrite `json:"transition,omitempty"`
	ID               string               `json:"id,omitempty"` // "" = a new belief
	SpaceID          string               `json:"space_id"`
	ExpectedRevision int64                `json:"expected_revision,omitempty"` // 0 for a new belief, else the current head (CAS)
	RequestID        string               `json:"request_id,omitempty"`        // idempotency within a principal
	Acknowledges     []MemoryRef          `json:"acknowledges,omitempty"`      // corrections the writer has seen (guard)

	Statement     string           `json:"statement"`
	StatementLang string           `json:"statement_lang,omitempty"`
	RecordKind    string           `json:"record_kind"`
	Attribution   Attribution      `json:"attribution,omitempty"`
	Basis         Basis            `json:"basis"`
	Status        string           `json:"status"`
	Scope         Scope            `json:"scope"`
	Note          *NoteDetails     `json:"note,omitempty"`
	TaskLinks     *TaskLinkChanges `json:"task_links,omitempty"`
	HomeContexts  []string         `json:"home_context_ids,omitempty"`
	Evidence      []EvidenceRef    `json:"evidence,omitempty"`
	Premises      []MemoryRef      `json:"premises,omitempty"`
	Supersedes    []MemoryRef      `json:"supersedes,omitempty"`
	ValidFrom     *time.Time       `json:"valid_from,omitempty"`
	ValidUntil    *time.Time       `json:"valid_until,omitempty"`
	OccurredAt    *time.Time       `json:"occurred_at,omitempty"`
	Confidence    *float64         `json:"confidence,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	// Time precisions are omitted when empty: the canonical bytes (and belief_v1 digest) of a
	// write without them are unchanged. A write that sets one has another digest.
	ValidFromPrecision  TimePrecision `json:"valid_from_precision,omitempty"`
	ValidUntilPrecision TimePrecision `json:"valid_until_precision,omitempty"`
	OccurredAtPrecision TimePrecision `json:"occurred_at_precision,omitempty"`
}

// Normalize returns w with an empty Attribution replaced by "unknown" (never "user").
// Validate does not mutate; callers normalise before computing the canonical digest.
func (w BeliefWrite) Normalize() BeliefWrite {
	if w.Note != nil && len(w.Note.TagIDs) > 0 {
		note := *w.Note
		note.TagIDs = sortedIDs(note.TagIDs)
		w.Note = &note
	}
	if d := w.TaskLinks; d != nil {
		if len(d.Add)+len(d.Remove) == 0 {
			w.TaskLinks = nil
		} else {
			w.TaskLinks = &TaskLinkChanges{Add: sortedIDs(d.Add), Remove: sortedIDs(d.Remove)}
		}
	}
	if w.Attribution == "" {
		w.Attribution = AttributionUnknown
	}
	return w
}

// maxLangLen bounds a language tag; RFC 5646 sets no limit, 64 is a deliberate cap.
const maxLangLen = 64

// validLang is a stdlib-only BCP 47 shape check (empty means unknown and is valid): total
// length at most maxLangLen (64, so that the long -u-/-x- tags of the Sol probe pass), hyphen-separated non-empty subtags of 1..8 ASCII letters or digits, and
// a primary language subtag of 2..3 or 5..8 letters. It does not consult the IANA registry,
// does not check subtag order or per-position classes (script, region, variants, extensions,
// private use), does not accept private-use-only tags ("x-..."), and does not canonicalise; the value is stored exactly as given.
func validLang(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > maxLangLen {
		return false
	}
	for i, sub := range strings.Split(s, "-") {
		if len(sub) < 1 || len(sub) > 8 {
			return false
		}
		for _, r := range sub {
			letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
			if !(letter || r >= '0' && r <= '9') {
				return false
			}
			if i == 0 && !letter {
				return false
			}
		}
		if i == 0 && (len(sub) < 2 || len(sub) == 4) {
			return false
		}
	}
	return true
}

func validBeliefRef(r MemoryRef) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Kind != RefBelief {
		return fmt.Errorf("memory ref: only beliefs are allowed here: %w", ErrInvalid)
	}
	return nil
}

// ValidateForRemember is Validate plus the top-level rule of Remember: a non-empty RequestID
// of at most 256 bytes. Writes nested in a ReviseRequest use Validate and carry no RequestID.
func (w BeliefWrite) ValidateForRemember() error {
	if w.RequestID == "" || len(w.RequestID) > MaxRequestIDBytes {
		return fmt.Errorf("belief write: remember needs a request id of 1..%d bytes: %w", MaxRequestIDBytes, ErrInvalid)
	}
	return w.Validate()
}

// hasDuplicateRef reports whether refs contains the same MemoryRef twice.
func hasDuplicateRef(refs []MemoryRef) bool {
	seen := make(map[MemoryRef]bool, len(refs))
	for _, r := range refs {
		if seen[r] {
			return true
		}
		seen[r] = true
	}
	return false
}

// Validate implements the storage-free rules of RFC-014 §2 and §9. RequestID is optional
// here (see ValidateForRemember).
func (w BeliefWrite) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("belief write: "+format+": %w", append(a, ErrInvalid)...)
	}
	if w.SpaceID == "" {
		return bad("empty space id")
	}
	if w.ID != "" && w.ExpectedRevision <= 0 {
		return bad("an existing belief needs expected revision > 0")
	}
	if w.ID == "" && w.ExpectedRevision != 0 {
		return bad("a new belief must have expected revision 0")
	}
	if len(w.RequestID) > MaxRequestIDBytes {
		return bad("request id over %d bytes", MaxRequestIDBytes)
	}
	if n := len(w.Statement); n < 1 || n > MaxStatementBytes || !utf8.ValidString(w.Statement) {
		return bad("statement must be 1..%d bytes of UTF-8", MaxStatementBytes)
	}
	if !validLang(w.StatementLang) {
		return bad("malformed statement language")
	}
	if !knownRecordKind(w.RecordKind) {
		return bad("unknown record kind %q", w.RecordKind)
	}
	if w.Attribution != "" && !w.Attribution.known() {
		return bad("unknown attribution %q", w.Attribution)
	}
	if !knownStatus(w.Status) {
		return bad("unknown status %q", w.Status)
	}
	if w.PlacementSource != nil {
		if w.ID != "" || w.Note == nil || len(w.HomeContexts) != 1 {
			return InvalidField("placement_source is for a new note in an area")
		}
		if err := ValidatePlacementSource(w.PlacementSource); err != nil {
			return err
		}
	}
	if err := w.Scope.Validate(); err != nil {
		return err
	}
	if w.Transition != nil {
		if err := w.Transition.validate(w); err != nil {
			return err
		}
	}
	if w.TaskLinks != nil {
		if err := w.TaskLinks.validate(w); err != nil {
			return err
		}
	}
	if w.Note != nil {
		if err := w.Note.validate(w); err != nil {
			return err
		}
	}
	if len(w.HomeContexts) > MaxHomeContexts {
		return bad("more than %d home contexts", MaxHomeContexts)
	}
	for _, c := range w.HomeContexts {
		if c == "" {
			return bad("empty home context id")
		}
	}
	if len(w.Acknowledges) > MaxAcknowledges {
		return bad("more than %d acknowledges", MaxAcknowledges)
	}
	if len(w.Evidence) > MaxEvidenceRefs || len(w.Premises) > MaxPremises || len(w.Supersedes) > MaxSupersedes {
		return bad("too many evidence, premises or supersedes")
	}
	for _, e := range w.Evidence {
		if err := e.Validate(); err != nil {
			return err
		}
	}
	for _, p := range w.Premises {
		if err := validBeliefRef(p); err != nil {
			return err
		}
		if w.ID != "" && p.ID == w.ID {
			return bad("premise references the belief itself")
		}
	}
	for _, s := range w.Supersedes {
		if err := validBeliefRef(s); err != nil {
			return err
		}
		if w.ID != "" && s.ID == w.ID {
			return bad("supersedes references the belief itself")
		}
	}
	if hasDuplicateRef(w.Premises) || hasDuplicateRef(w.Supersedes) || hasDuplicateRef(w.Acknowledges) {
		return bad("duplicate ref in premises, supersedes or acknowledges")
	}
	for _, a := range w.Acknowledges {
		if err := a.Validate(); err != nil {
			return err
		}
		if a.Kind != RefCorrection {
			return bad("only corrections can be acknowledged")
		}
	}
	switch w.Basis {
	case BasisReported, BasisObserved:
		if len(w.Evidence) == 0 {
			return bad("basis %s needs evidence", w.Basis)
		}
	case BasisInferred:
		if len(w.Evidence) == 0 && len(w.Premises) == 0 {
			return bad("basis inferred needs evidence or premises")
		}
	case BasisUnsupported:
	case BasisUnclassified:
		return bad("basis unclassified is not accepted for new writes")
	default:
		return bad("unknown basis %q", w.Basis)
	}
	if len(w.Reason) > MaxReasonBytes || !utf8.ValidString(w.Reason) {
		return bad("reason over %d bytes or not UTF-8", MaxReasonBytes)
	}
	if w.Confidence != nil {
		if c := *w.Confidence; math.IsNaN(c) || math.IsInf(c, 0) || c < 0 || c > 1 {
			return bad("confidence must be finite and within [0,1]")
		}
	}
	if w.ValidFrom != nil && w.ValidUntil != nil && w.ValidFrom.After(*w.ValidUntil) {
		return bad("valid_from after valid_until")
	}
	return validTimePrecisions(w.ValidFrom, w.ValidUntil, w.OccurredAt, w.ValidFromPrecision, w.ValidUntilPrecision, w.OccurredAtPrecision)
}

// ConflictError is a CAS failure; Current is the head the caller lost to.
type ConflictError struct{ Current MemoryRef }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("revision conflict: current head is %s %s revision %d", e.Current.Kind, e.Current.ID, e.Current.Revision)
}

func (e *ConflictError) Unwrap() error { return ErrConflict }

// BeliefReceipt is the result of Remember.
type BeliefReceipt struct {
	PinUsage        *PinUsage              `json:"pin_usage,omitempty"`
	Transition      *TaskTransitionReceipt `json:"transition,omitempty"`
	Ref             MemoryRef              `json:"ref"`
	Status          string                 `json:"status"`                     // actual status after the guard
	ForcedCandidate []MemoryRef            `json:"forced_candidate,omitempty"` // corrections that made the status candidate
	Replayed        bool                   `json:"replayed,omitempty"`
}

// CorrectionOutcome is what a correction does to its targets.
type CorrectionOutcome string

const (
	OutcomeNarrowed  CorrectionOutcome = "narrowed"
	OutcomeReplaced  CorrectionOutcome = "replaced"
	OutcomeRetracted CorrectionOutcome = "retracted"
	OutcomeUncertain CorrectionOutcome = "uncertain"
)

func (o CorrectionOutcome) known() bool {
	switch o {
	case OutcomeNarrowed, OutcomeReplaced, OutcomeRetracted, OutcomeUncertain:
		return true
	}
	return false
}

// Correction is an immutable, addressable object: MemoryRef{correction, ID, 1}.
type Correction struct {
	ID         string            `json:"id"`
	SpaceID    string            `json:"space_id"`
	Targets    []MemoryRef       `json:"targets"` // exact belief revisions
	Anchors    []EvidenceRef     `json:"anchors,omitempty"`
	Rejected   string            `json:"rejected"` // the reading that must not come back
	Corrected  string            `json:"corrected,omitempty"`
	Outcome    CorrectionOutcome `json:"outcome"`
	Scope      *Scope            `json:"scope,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	Author     string            `json:"author"`
	RecordedAt time.Time         `json:"recorded_at"`
	Resulting  []MemoryRef       `json:"resulting,omitempty"` // revisions written in the same transaction
}

func (c Correction) Ref() MemoryRef { return MemoryRef{Kind: RefCorrection, ID: c.ID, Revision: 1} }

// CorrectionWrite is what the writer states; ID, Author and RecordedAt are set by storage.
type CorrectionWrite struct {
	Targets   []MemoryRef       `json:"targets"`
	Anchors   []EvidenceRef     `json:"anchors,omitempty"`
	Rejected  string            `json:"rejected"`
	Corrected string            `json:"corrected,omitempty"`
	Outcome   CorrectionOutcome `json:"outcome"`
	Scope     *Scope            `json:"scope,omitempty"`
	Reason    string            `json:"reason,omitempty"`
}

// Validate implements the storage-free rules of RFC-014 §3.
func (c CorrectionWrite) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("correction: "+format+": %w", append(a, ErrInvalid)...)
	}
	if len(c.Targets) < 1 {
		return bad("at least one target is required")
	}
	if len(c.Targets) > MaxTargets {
		return bad("more than %d targets", MaxTargets)
	}
	seen := map[MemoryRef]bool{}
	for _, t := range c.Targets {
		if err := validBeliefRef(t); err != nil {
			return err
		}
		if seen[t] {
			return bad("duplicate target")
		}
		seen[t] = true
	}
	if n := len(c.Rejected); n < 1 || n > MaxRejectedBytes || !utf8.ValidString(c.Rejected) {
		return bad("rejected must be 1..%d bytes of UTF-8", MaxRejectedBytes)
	}
	if len(c.Corrected) > MaxCorrectedBytes || !utf8.ValidString(c.Corrected) {
		return bad("corrected over %d bytes or not UTF-8", MaxCorrectedBytes)
	}
	if len(c.Reason) > MaxReasonBytes || !utf8.ValidString(c.Reason) {
		return bad("reason over %d bytes or not UTF-8", MaxReasonBytes)
	}
	if !c.Outcome.known() {
		return bad("unknown outcome %q", c.Outcome)
	}
	if c.Scope != nil {
		if err := c.Scope.Validate(); err != nil {
			return err
		}
	}
	if c.Outcome == OutcomeNarrowed && c.Scope == nil {
		return bad("narrowed requires a scope")
	}
	if len(c.Anchors) > MaxAnchors {
		return bad("more than %d anchors", MaxAnchors)
	}
	for _, a := range c.Anchors {
		if err := a.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ReviseRequest is one atomic correction plus the revisions that realise it.
type ReviseRequest struct {
	SpaceID    string          `json:"space_id"`
	RequestID  string          `json:"request_id"`
	Correction CorrectionWrite `json:"correction"`
	Writes     []BeliefWrite   `json:"writes"` // new revisions of the targets and/or new beliefs
}

// Validate checks the request and, without storage, that the writes can realise the
// outcome: every target gets a new head written against its exact revision, narrowed
// heads carry Correction.Scope, retracted heads are retracted, uncertain heads are
// disputed, and replaced targets are superseded by a write that lists them in Supersedes.
// Whether each target is still the head is storage's job.
//
// Nested writes are not requests of their own: they must have an empty RequestID and a
// SpaceID that is empty or equal to the outer one; the outer SpaceID and RequestID apply and
// Revise returns one outer receipt. At most MaxReviseWrites writes, at most
// MaxReviseStatementBytes of Statement bytes in total, and at most one write per belief ID.
// The outcome is checked against the writes as given, after (and independent of) the
// storage-side guard, which must not turn a terminal status back into a live one.
func (r ReviseRequest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("revise: "+format+": %w", append(a, ErrInvalid)...)
	}
	if r.SpaceID == "" || r.RequestID == "" || len(r.RequestID) > MaxRequestIDBytes {
		return bad("space id and request id (<= %d bytes) are required", MaxRequestIDBytes)
	}
	if err := r.Correction.Validate(); err != nil {
		return err
	}
	if len(r.Writes) > MaxReviseWrites {
		return bad("more than %d writes", MaxReviseWrites)
	}
	ids := map[string]bool{}
	total := 0
	for _, w := range r.Writes {
		if w.RequestID != "" {
			return bad("a nested write must not carry its own request id")
		}
		if w.SpaceID != "" && w.SpaceID != r.SpaceID {
			return bad("write in another space")
		}
		nested := w
		nested.SpaceID = r.SpaceID
		if err := nested.Validate(); err != nil {
			return err
		}
		total += len(w.Statement)
		if total > MaxReviseStatementBytes {
			return bad("statements over %d bytes in total", MaxReviseStatementBytes)
		}
		if w.ID != "" {
			if ids[w.ID] {
				return bad("two writes for belief %s", w.ID)
			}
			ids[w.ID] = true
		}
	}
	for _, t := range r.Correction.Targets {
		var head *BeliefWrite
		for i := range r.Writes {
			if w := &r.Writes[i]; w.ID == t.ID && w.ExpectedRevision == t.Revision {
				head = w
			}
		}
		if head == nil {
			return bad("no write for target %s revision %d", t.ID, t.Revision)
		}
		switch r.Correction.Outcome {
		case OutcomeNarrowed:
			if !head.Scope.equal(*r.Correction.Scope) {
				return bad("narrowed: write for %s must carry the correction scope", t.ID)
			}
		case OutcomeRetracted:
			if head.Status != StatusRetracted {
				return bad("retracted: write for %s must have status retracted", t.ID)
			}
		case OutcomeUncertain:
			if head.Status != StatusDisputed {
				return bad("uncertain: write for %s must have status disputed", t.ID)
			}
		case OutcomeReplaced:
			if head.Status != StatusSuperseded {
				return bad("replaced: write for %s must have status superseded", t.ID)
			}
			found := false
			for _, w := range r.Writes {
				for _, s := range w.Supersedes {
					if s == t {
						found = true
					}
				}
			}
			if !found {
				return bad("replaced: no write supersedes %s revision %d", t.ID, t.Revision)
			}
		}
	}
	return nil
}

// CorrectionReceipt is the result of Revise.
type CorrectionReceipt struct {
	Correction  MemoryRef   `json:"correction"`
	Resulting   []MemoryRef `json:"resulting"`
	Invalidated int         `json:"invalidated"` // direct dependents (premise on a target revision)
	Replayed    bool        `json:"replayed,omitempty"`
}

// Freshness is computed on every read, never taken from an index.
type Freshness string

const (
	FreshnessCurrent     Freshness = "current"
	FreshnessStale       Freshness = "stale"
	FreshnessUnavailable Freshness = "unavailable"
	// FreshnessUnverified means the freshness check ran out of its FreshnessBudget before it
	// could prove the revision current. It is never current: the text is not served as such.
	FreshnessUnverified Freshness = "unverified"
)

// Reasons of a MemoryView.
const (
	ReasonNotHead            = "not_head"
	ReasonCorrected          = "corrected"
	ReasonPremiseStale       = "premise_stale"
	ReasonPremiseUnavailable = "premise_unavailable"
	ReasonQuarantined        = "quarantined"
	ReasonTraversalLimit     = "traversal_limit"  // with FreshnessUnverified
	ReasonRootUnavailable    = "root_unavailable" // an inherited evidence root is deleted or missing
	ReasonDenied             = "denied"           // an inherited evidence root is not accessible to the caller
)

// Freshness budget. The check that a revision is current walks its premises transitively; its
// node budget is separate from EvidenceRequest.MaxDepth, which only bounds explanation.
const (
	DefaultFreshnessNodes = 4096
	MaxFreshnessNodes     = 1 << 16
)

// FreshnessBudget bounds the premise walk of one freshness computation by visited nodes.
// Exhausting it yields FreshnessUnverified with ReasonTraversalLimit, never current.
type FreshnessBudget struct {
	MaxNodes int `json:"max_nodes,omitempty"` // 0 = DefaultFreshnessNodes
}

// Normalize fills the default for a zero MaxNodes.
func (b FreshnessBudget) Normalize() FreshnessBudget {
	if b.MaxNodes == 0 {
		b.MaxNodes = DefaultFreshnessNodes
	}
	return b
}

// Validate checks the budget as it would look after Normalize; negative or over-maximum
// values are rejected, not clamped.
func (b FreshnessBudget) Validate() error {
	if n := b.Normalize().MaxNodes; n < 1 || n > MaxFreshnessNodes {
		return fmt.Errorf("freshness budget: max nodes must be 1..%d: %w", MaxFreshnessNodes, ErrInvalid)
	}
	return nil
}

// MemoryCheck is the serving-time verdict for one input ref of FilterCurrentMemory.
type MemoryCheck struct {
	Ref       MemoryRef `json:"ref"`
	Head      int64     `json:"head"`
	Freshness Freshness `json:"freshness"`
	Reason    string    `json:"reason,omitempty"` // one of the Reason* values when not current
}

// MemoryView is the exact requested revision plus its freshness. For unavailable memory
// no text is returned.
type MemoryView struct {
	Belief      *Belief     `json:"belief,omitempty"`
	Correction  *Correction `json:"correction,omitempty"`
	Head        int64       `json:"head"`
	Freshness   Freshness   `json:"freshness"`
	Reasons     []string    `json:"reasons,omitempty"`
	Corrections []MemoryRef `json:"corrections,omitempty"` // corrections aimed at any revision of this belief
	// CanDrillDown is true only when Evidence(Ref) is supported and has something to show. Evidence
	// of a correction ref is not supported in this slice (ErrInvalid), so a correction is never
	// drillable.
	CanDrillDown bool `json:"can_drill_down"`
}

// Evidence request defaults and maxima.
const (
	DefaultEvidenceItems = 50
	MaxEvidenceItems     = 200
	DefaultEvidenceBytes = 16 << 10
	MaxEvidenceBytes     = 64 << 10
	DefaultEvidenceDepth = 8
	MaxEvidenceDepth     = 32
)

// EvidenceTraversalVersion names the walk order a Cursor is valid for.
const EvidenceTraversalVersion = "bfs/1"

// Truncation reasons of an EvidenceResult.
const (
	TruncatedItems          = "items"
	TruncatedBytes          = "bytes"
	TruncatedDepth          = "depth"
	TruncatedOversizedQuote = "oversized_quote" // one quote exceeds MaxBytes; never truncated; no cursor
)

// EvidenceRequest pages the deterministic BFS from an exact revision to its roots. Only belief
// refs are supported in this slice; a correction ref is ErrInvalid. For a belief that is closed
// (quarantined, a root deleted or a revision missing) the items carry Unavailable markers only,
// never a quote, actor, time or context.
//
// A Cursor is bound to the authenticated principal, the space, Ref, MaxDepth and
// EvidenceTraversalVersion ("bfs/1"); any mismatch is ErrInvalid. Deletion and access are
// rechecked on every page. MaxBytes counts quote bytes only, not the wire size.
type EvidenceRequest struct {
	Ref      MemoryRef `json:"ref"`
	Cursor   string    `json:"cursor,omitempty"`
	MaxItems int       `json:"max_items,omitempty"` // default 50, <= 200
	MaxBytes int       `json:"max_bytes,omitempty"` // quote bytes, default 16 KiB, <= 64 KiB
	MaxDepth int       `json:"max_depth,omitempty"` // default 8, <= 32
}

// Normalize fills the defaults for zero fields.
func (r EvidenceRequest) Normalize() EvidenceRequest {
	if r.MaxItems == 0 {
		r.MaxItems = DefaultEvidenceItems
	}
	if r.MaxBytes == 0 {
		r.MaxBytes = DefaultEvidenceBytes
	}
	if r.MaxDepth == 0 {
		r.MaxDepth = DefaultEvidenceDepth
	}
	return r
}

// Validate checks the request as it would look after Normalize; negative or over-maximum
// values are rejected, not clamped.
func (r EvidenceRequest) Validate() error {
	if err := r.Ref.Validate(); err != nil {
		return err
	}
	n := r.Normalize()
	if n.MaxItems < 1 || n.MaxItems > MaxEvidenceItems ||
		n.MaxBytes < 1 || n.MaxBytes > MaxEvidenceBytes ||
		n.MaxDepth < 1 || n.MaxDepth > MaxEvidenceDepth {
		return fmt.Errorf("evidence request: budget out of range: %w", ErrInvalid)
	}
	return nil
}

// EvidenceItem is one support found by the walk.
type EvidenceItem struct {
	Role           string     `json:"role"` // direct|premise
	Depth          int        `json:"depth"`
	Via            MemoryRef  `json:"via"` // the belief revision resting on this support
	Span           *SpanRef   `json:"span,omitempty"`
	Event          *SourceRef `json:"event,omitempty"` // event-level support: Quote empty, no span invented
	Quote          string     `json:"quote,omitempty"` // exactly Part.Text[Start:End]
	Actor          string     `json:"actor,omitempty"` // role in the source: user|assistant|tool|system
	OccurredAt     *time.Time `json:"occurred_at,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	ContextID      string     `json:"context_id,omitempty"`
	Workspace      *Workspace `json:"workspace,omitempty"`
	Provider       string     `json:"provider,omitempty"`
	Premise        *MemoryRef `json:"premise,omitempty"`
	Unavailable    string     `json:"unavailable,omitempty"` // deleted|missing|denied instead of a substitute
}

// EvidenceResult is one page of the walk.
type EvidenceResult struct {
	Ref              MemoryRef      `json:"ref"`
	Items            []EvidenceItem `json:"items"`
	Truncated        bool           `json:"truncated"`
	TruncationReason string         `json:"truncation_reason,omitempty"` // items|bytes|depth|oversized_quote|""
	Cursor           string         `json:"cursor,omitempty"`
	NoContinuation   string         `json:"no_continuation,omitempty"` // required when Truncated && Cursor == ""
}

// Validate checks the truncation bookkeeping.
func (r EvidenceResult) Validate() error {
	if r.Truncated && r.Cursor == "" && r.NoContinuation == "" {
		return fmt.Errorf("evidence result: truncated without cursor needs no_continuation: %w", ErrInvalid)
	}
	if r.Truncated {
		switch r.TruncationReason {
		case TruncatedItems, TruncatedBytes, TruncatedDepth:
		case TruncatedOversizedQuote:
			if r.Cursor != "" || r.NoContinuation == "" {
				return fmt.Errorf("evidence result: oversized_quote has no cursor and needs no_continuation: %w", ErrInvalid)
			}
		default:
			return fmt.Errorf("evidence result: truncated needs a known reason: %w", ErrInvalid)
		}
	} else if r.Cursor != "" || r.TruncationReason != "" {
		return fmt.Errorf("evidence result: cursor or reason without truncation: %w", ErrInvalid)
	}
	return nil
}

func evidenceEvent(e EvidenceRef) (string, bool) {
	switch {
	case e.Event != nil && e.Span == nil:
		return e.Event.EventID, e.Event.EventID != ""
	case e.Span != nil && e.Event == nil:
		return e.Span.EventID, e.Span.EventID != ""
	}
	return "", false
}

// EvidenceOverlaps is the guard rule of RFC-014 §3 as amended by §9 (R3), conservative v1:
//   - different event_id: false;
//   - any event-level ref of the same event: true;
//   - two spans of different revisions of the same event: true (byte ranges of different
//     versions are never compared by guess);
//   - two spans of the same revision and the same PartIndex: half-open byte intersection of
//     [Start, End), so adjacent spans do not overlap;
//   - two spans of the same revision and different parts: false.
//
// Two disjoint spans of one revision therefore do not overlap. Malformed refs overlap nothing.
func EvidenceOverlaps(a, b EvidenceRef) bool {
	if a.Validate() != nil || b.Validate() != nil {
		return false
	}
	ae, ok := evidenceEvent(a)
	if !ok {
		return false
	}
	be, ok := evidenceEvent(b)
	if !ok || ae != be {
		return false
	}
	if a.Span == nil || b.Span == nil {
		return true
	}
	if a.Span.Revision != b.Span.Revision {
		return true
	}
	return a.Span.PartIndex == b.Span.PartIndex && a.Span.Start < b.Span.End && b.Span.Start < a.Span.End
}

// BeliefCursor is the keyset position of a belief scan.
type BeliefCursor struct {
	AfterBeliefID string `json:"after_belief_id"`
}

// BeliefBatchItem is one scanned current head. An oversized belief carries no body: Belief
// is nil if and only if Oversized is true, and Ref still names the exact revision.
//
// Roots are the transitive source roots of ALL revisions of the belief (the verified R1 closure of
// the scan), deduplicated and ordered by event_id, revision, part index (-1 for an event-level
// root), utf8_start. They are empty when Oversized, and may also be empty for a belief with no
// source roots at all (for example an unsupported belief). Roots are informational for index
// building and not an authority: the index writer must verify them itself.
type BeliefBatchItem struct {
	Ref       MemoryRef     `json:"ref"`
	Belief    *Belief       `json:"belief,omitempty"`
	Oversized bool          `json:"oversized,omitempty"`
	Roots     []EvidenceRef `json:"roots,omitempty"`
}

// Validate checks the nil-iff-oversized rule and the ref.
func (i BeliefBatchItem) Validate() error {
	if err := validBeliefRef(i.Ref); err != nil {
		return err
	}
	if (i.Belief == nil) != i.Oversized {
		return fmt.Errorf("belief batch item: belief is nil if and only if oversized: %w", ErrInvalid)
	}
	if i.Oversized && len(i.Roots) > 0 {
		return fmt.Errorf("belief batch item: oversized item carries no roots: %w", ErrInvalid)
	}
	for _, r := range i.Roots {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	if i.Belief != nil && (i.Belief.ID != i.Ref.ID || i.Belief.Revision != i.Ref.Revision) {
		return fmt.Errorf("belief batch item: belief body does not match ref: %w", ErrInvalid)
	}
	return nil
}

// BeliefBatch is read in one short transaction together with both watermarks (also when it
// is empty). Items are current heads (never quarantined). Next is nil at the end.
type BeliefBatch struct {
	Items []BeliefBatchItem `json:"items"`
	Next  *BeliefCursor     `json:"next,omitempty"`
	// Ineligible counts heads known to be ineligible: quarantined, any transitive root deleted or
	// missing, or a missing exact revision. They are correctly absent from an index.
	Ineligible int `json:"ineligible"`
	// Skipped counts heads examined but not proven: denied, unverified (traversal limit), of an
	// unknown status or with an erased body. Invariant: examined heads =
	// len(Items)+Ineligible+Skipped, so a caller can prove that a full keyset walk covered every head.
	Skipped          int   `json:"skipped,omitempty"`
	MemoryWatermark  int64 `json:"memory_watermark"`
	ControlWatermark int64 `json:"control_watermark"`
}

// ValidLang reports whether s is an acceptable statement language tag ("" = unknown is valid).
func ValidLang(s string) bool { return validLang(s) }
