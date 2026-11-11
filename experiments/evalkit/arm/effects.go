package arm

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
)

// The effects the executor depends on. They are implemented later over rundb/attempt
// (armdb); this package imports none of them.

var (
	// ErrDrift: a step was registered again with a different identity, or the stored
	// configuration differs from the current one.
	ErrDrift = errors.New("arm: drift")
	// ErrNotAdmitted: Admission.Admit refused the attempt (budget, calls cap).
	ErrNotAdmitted = errors.New("arm: attempt not admitted")
	// ErrInputTooLarge: Admission.Admit refused an input above Limits.MaxModelInputBytes.
	// The executor ends the task with protocol_error before any registration or reserve.
	ErrInputTooLarge = errors.New("arm: model input exceeds MaxModelInputBytes")
)

// AttemptRef names one paid attempt: a task, a step index and a retry ordinal.
type AttemptRef struct {
	Task    TaskKey
	Step    int
	Ordinal int
}

// ID is the stable attempt id (a length-framed hash of the tuple, so ids of different
// tasks can never collide). ModelCaller and Admission use it as an idempotency key.
func (a AttemptRef) ID() string {
	return "att-" + frameHash("arm/attempt/1", a.Task.CaseID, a.Task.Cell,
		strconv.Itoa(a.Task.Replicate), strconv.Itoa(a.Step), strconv.Itoa(a.Ordinal))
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

// CallResult is what one attempt returned. Usage is stored as given.
type CallResult struct {
	Status  CallStatus
	Payload []byte
	Usage   json.RawMessage
}

// ModelCaller performs exactly one model attempt. Call is idempotent per attempt id: a
// repeated id returns the recorded result (or unknown if the first attempt has none)
// and never pays again. A non-nil error is infrastructure failure.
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
	// Admit reserves budget for the attempt. ErrNotAdmitted ends the task budget_blocked.
	Admit(ctx context.Context, att AttemptRef, requestSHA256 string, inputBytes int) error
	// Settle records how the attempt ended. SettleUnknown keeps the reserve held.
	Settle(ctx context.Context, att AttemptRef, status SettleStatus) error
}

// ToolCall is one tool execution against the pinned snapshot. Target is the resolved
// "handle" argument, if the call had one.
type ToolCall struct {
	Name     string
	Args     json.RawMessage
	Target   *HandleTarget
	Snapshot string
}

// ToolItem is one whole delivery unit; the executor renders and truncates by unit.
type ToolItem struct {
	Target HandleTarget
	Text   string
}

// ToolResult is the dispatcher's typed answer. Items matter only for ToolOK and
// ToolTruncated. StoreIdentity must equal the pinned snapshot or the task drifts.
type ToolResult struct {
	Code          ToolCode
	Items         []ToolItem
	StoreIdentity string
	IndexIdentity string
}

// ToolDispatcher executes one allowed tool. A failed route is ToolRouteFailed, never an
// error and never ToolNoHit; an error is infrastructure failure.
type ToolDispatcher interface {
	Dispatch(ctx context.Context, call ToolCall) (ToolResult, error)
}

// ConfigBinding is the immutable configuration of a task. It is stored before the first
// effect and compared with == on every run: any difference is drift, nothing is written.
type ConfigBinding struct {
	SpecDigest string // digest of the full canonical ArmSpec, computed by the caller
	ProfileID  string
	Task       TaskKey
	StorePin   string
	CaseSHA256 string
}

// StepIdentity identifies one child step, registered before it is dispatched.
type StepIdentity struct {
	Index         int
	Kind          StepKind
	Tool          string
	RequestSHA256 string
	Snapshot      string
}

// StepRecord is one journaled child step.
type StepRecord struct {
	Identity  StepIdentity
	Failed    int // failed technical attempts so far
	Committed bool
	Model     *ModelObservation
	Usage     json.RawMessage
	Tool      *ToolObservation
	Targets   []HandleTarget // delivered targets in order
}

// StepCommit stores a finished step: its observation and, for a tool, the targets it
// delivered, in one write.
type StepCommit struct {
	Index   int
	Model   *ModelObservation
	Usage   json.RawMessage
	Tool    *ToolObservation
	Targets []HandleTarget
}

// JournalState is the stored state of one task.
type JournalState struct {
	Config   *ConfigBinding // nil until the first run
	Steps    []StepRecord
	Terminal TerminalOutcome // empty until a non-final terminal is saved
}

// StepJournal is the durable step log of one task.
type StepJournal interface {
	Load(ctx context.Context, task TaskKey) (JournalState, error)
	// BindConfig stores the binding if none exists; a different stored one is ErrDrift.
	BindConfig(ctx context.Context, task TaskKey, b ConfigBinding) error
	// Register records a step before it runs. The same identity returns the stored
	// record; a different one is ErrDrift.
	Register(ctx context.Context, task TaskKey, id StepIdentity) (StepRecord, error)
	// RecordFailure counts one failed technical attempt on a step.
	RecordFailure(ctx context.Context, task TaskKey, index int) error
	CommitStep(ctx context.Context, task TaskKey, c StepCommit) error
	// SaveTerminal persists a non-final terminal so a rerun never retries it.
	SaveTerminal(ctx context.Context, task TaskKey, code TerminalOutcome) error
}
