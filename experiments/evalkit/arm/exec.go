package arm

import "context"

// Handle is an opaque per-case token standing for one issued MemoryRef at an exact
// revision. It is meaningful only within the case that issued it.
type Handle string

// Cursor is an opaque paging token bound to one Handle and snapshot.
type Cursor string

// HandleTable maps handles to product references. It is owned by the executor side and
// scoped to one case; arms never see the underlying references.
type HandleTable interface {
	// Issue returns the handle for ref at revision, creating it on first delivery.
	Issue(ref, revision string) Handle
	// Resolve returns the reference and revision, or ok=false for a foreign, stale or
	// unknown handle (which the executor reports as ToolRefused).
	Resolve(h Handle) (ref, revision string, ok bool)
	// BindCursor ties a paging cursor to a handle and snapshot; CheckCursor verifies it.
	BindCursor(h Handle, snapshot, raw string) Cursor
	CheckCursor(h Handle, snapshot string, c Cursor) bool
}

// Outcome is the executor's result for one parent logical task.
type Outcome struct {
	Code TerminalOutcome `json:"code"`
	// Final is set only when Code == OutcomeFinal.
	Final *Final `json:"final,omitempty"`
	// TranscriptSHA256 identifies the immutable transcript (private bytes stay private).
	TranscriptSHA256 string `json:"transcript_sha256"`
	Decisions        int    `json:"decisions"`
	DeliveredBytes   int    `json:"delivered_bytes"`
}

// Executor drives an Arm over one case. Implementations own model and tool effects,
// admission before every paid attempt, retries, unknown handling, fencing, journal
// and limit enforcement. This checkpoint defines the signature only.
type Executor interface {
	Run(ctx context.Context, a Arm, in CaseInput) (Outcome, error)
}
