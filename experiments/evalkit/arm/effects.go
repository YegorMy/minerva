package arm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Narrow effect interfaces the executor depends on. They are implemented later by the
// rundb/attempt adapters; this package imports none of them.

var (
	// ErrDrift is returned by StepJournal.Register when a step index is registered again
	// with a different identity.
	ErrDrift = errors.New("arm: step identity drift")
	// ErrNotAdmitted is returned by Admission.Admit when an attempt is refused.
	ErrNotAdmitted = errors.New("arm: attempt not admitted")
)

// AttemptRef names one paid attempt: a logical task, a step index and an ordinal.
type AttemptRef struct {
	Task    TaskKey
	Step    int
	Ordinal int
}

// ID is the stable attempt id. Model callers must treat it as an idempotency key.
func (a AttemptRef) ID() string {
	return fmt.Sprintf("%s/%s/%d/s%d/a%d", a.Task.CaseID, a.Task.Cell, a.Task.Replicate, a.Step, a.Ordinal)
}

// CallStatus is the classified result of one model attempt.
type CallStatus string

// Call statuses. Only CallFailedTransport is retried.
const (
	CallOK              CallStatus = "ok"
	CallFailedTransport CallStatus = "failed_transport"
	CallUnknown         CallStatus = "unknown"
	CallRefused         CallStatus = "refused"
	CallSchemaInvalid   CallStatus = "schema_invalid"
)

// CallResult is what one attempt returned. Usage is opaque to the executor: the full
// runner.Usage is stored in the journal as given.
type CallResult struct {
	Status  CallStatus
	Payload []byte
	Usage   json.RawMessage
}

// ModelCaller performs exactly one model attempt. Call is idempotent per AttemptRef.ID():
// a repeated id returns the recorded result (or unknown if the first attempt has none)
// and never pays again. A non-nil error is infrastructure failure, not a model outcome.
type ModelCaller interface {
	Call(ctx context.Context, att AttemptRef, req ModelRequest) (CallResult, error)
}

// SettleStatus is how an admitted attempt ended.
type SettleStatus string

// Settle statuses. An unknown attempt keeps its reservation.
const (
	SettleCommitted SettleStatus = "committed"
	SettleFailed    SettleStatus = "failed"
	SettleUnknown   SettleStatus = "unknown"
)

// Admission gates EVERY paid attempt. Admit is idempotent per attempt id.
type Admission interface {
	// Admit reserves budget for the attempt with the actual request fingerprint and
	// input size. ErrNotAdmitted means refusal (the task ends budget_blocked).
	Admit(ctx context.Context, att AttemptRef, requestSHA256 string, inputBytes int) error
	// Settle records the attempt end. SettleUnknown keeps the reserve held.
	Settle(ctx context.Context, att AttemptRef, status SettleStatus) error
}

// ToolCall is one tool execution against the pinned snapshot. Target and RawCursor are
// the executor-resolved forms of the opaque "handle" and "cursor" arguments.
type ToolCall struct {
	Name      string
	Args      json.RawMessage
	Target    *HandleTarget
	RawCursor string
	Snapshot  string
}

// ToolItem is one whole delivery unit; the executor renders and truncates by unit.
type ToolItem struct {
	Target HandleTarget
	Text   string
}

// ToolResult is the dispatcher's typed answer. Items are meaningful only for
// ToolOK/ToolTruncated. StoreIdentity must equal the pinned snapshot or the task drifts.
type ToolResult struct {
	Code          ToolCode
	Items         []ToolItem
	NextCursor    string
	StoreIdentity string
	IndexIdentity string
}

// ToolDispatcher executes one allowed tool. A non-nil error is infrastructure failure;
// a failed route is ToolRouteFailed, never an error and never ToolNoHit.
type ToolDispatcher interface {
	Dispatch(ctx context.Context, call ToolCall) (ToolResult, error)
}

// StepIdentity is the actual identity of one child step, registered before dispatch.
type StepIdentity struct {
	Index         int
	Kind          StepKind
	Tool          string
	RequestSHA256 string
	Snapshot      string
}

// CursorGrant records a cursor issued with a committed tool result.
type CursorGrant struct {
	Handle Handle
	Raw    string
}

// StepRecord is one journaled child step.
type StepRecord struct {
	Identity  StepIdentity
	Failed    int // failed technical attempts so far
	Committed bool
	Model     *ModelObservation
	Usage     json.RawMessage
	Tool      *ToolObservation
	Targets   []HandleTarget // delivered targets in committed order
	Cursor    *CursorGrant
}

// StepCommit atomically commits one step together with the resume binding.
type StepCommit struct {
	Index   int
	Model   *ModelObservation
	Usage   json.RawMessage
	Tool    *ToolObservation
	Targets []HandleTarget
	Cursor  *CursorGrant
	Binding ResumeBinding
}

// JournalState is the durable state of one logical task.
type JournalState struct {
	Steps    []StepRecord
	Terminal TerminalOutcome // empty until a non-final terminal is saved
	Binding  *ResumeBinding
}

// StepJournal is the durable step log of one logical task.
type StepJournal interface {
	Load(ctx context.Context, task TaskKey) (JournalState, error)
	// Register records the step identity before dispatch. Re-registering the same
	// identity returns the stored record; a different identity returns ErrDrift.
	Register(ctx context.Context, task TaskKey, id StepIdentity) (StepRecord, error)
	// RecordFailure counts one failed technical attempt on a step.
	RecordFailure(ctx context.Context, task TaskKey, index int) error
	// CommitStep stores the committed observation (bytes+SHA), delivered targets and the
	// resume binding in one atomic write.
	CommitStep(ctx context.Context, task TaskKey, c StepCommit) error
	// SaveTerminal persists a non-final terminal so that a rerun never retries it.
	SaveTerminal(ctx context.Context, task TaskKey, code TerminalOutcome) error
}
