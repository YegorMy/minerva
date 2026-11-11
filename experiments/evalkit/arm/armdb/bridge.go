package armdb

import (
	"errors"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/runner"
)

// Extension identity of the arm tables. The DDL is a constant of this package
// (arm_parent, arm_obs, arm_handle, arm_final); G3 open/read never creates it.
const (
	ExtName    = "arm"
	ExtVersion = 1
)

// ChildKind is the rundb task kind of one child model step.
const ChildKind = "arm-model-step"

var errNotImplemented = errors.New("armdb: not implemented")

// ErrInputTooLarge is returned by Admission.Admit when the model input exceeds
// Config.MaxModelInputBytes; nothing is registered, reserved or called.
var ErrInputTooLarge = errors.New("armdb: model input exceeds MaxModelInputBytes")

// Config wires one bridge for one writer acquisition.
type Config struct {
	Store FencedStore
	// Fence.Scope is the rundb budget scope of the cell; Fence.Owner is a fresh opaque
	// acquisition token generated per acquisition (renewal keeps it).
	Fence   WriterFence
	Backend runner.Backend
	Timeout time.Duration
	Now     func() time.Time
	// MaxModelInputBytes is checked before registration and admission.
	MaxModelInputBytes int
	// Reserve returns the hard per-attempt reserve in pico-USD for the actual request,
	// computed before Admit (request bytes + bounded overhead + max output, dearest tier).
	Reserve func(req runner.Request) (int64, error)
	// Hook is the crash-injection seam. Points: "bridge.after_admit" (rundb attempt
	// running, backend not yet called), "bridge.before_finish" (backend returned, nothing
	// finished), "bridge.after_finish" (FinishFenced done), and around every arm commit
	// "journal.commit_model_before|after", "journal.commit_tool_before|after".
	Hook func(point string) error
}

// ParentSpec is one scheduled parent logical answer task, created at seal.
type ParentSpec struct {
	Task arm.TaskKey
	// QID is the opaque question id the judge adapter keys on.
	QID string
}

// AnswerRecord is the normalised selected-answer record of a finalized parent.
type AnswerRecord struct {
	Task          arm.TaskKey
	QID           string
	Outcome       arm.TerminalOutcome
	Envelope      []byte // empty unless Outcome == final
	EnvelopeSHA   string
	TranscriptSHA string
	// Provenance only: the child decision that produced the final; never an alias of it.
	SourceChildTask string
	SourceAttempt   string
}

// Bridge implements arm.StepJournal, arm.Admission and arm.ModelCaller over a fenced
// rundb store plus attempt.RunTask (Retry=nil, pre-admitted journal, Finish only via
// FinishFenced).
type Bridge struct{}

// NewBridge validates cfg and returns a bridge.
func NewBridge(cfg Config) (*Bridge, error) { return nil, errNotImplemented }

// Init creates the arm tables via InitExtension under the fence (opt-in; idempotent).
func (b *Bridge) Init() error { return errNotImplemented }

// Seal creates the scheduled parents (the denominator) idempotently.
func (b *Bridge) Seal(parents []ParentSpec) error { return errNotImplemented }

// Journal is the durable arm.StepJournal.
func (b *Bridge) Journal() arm.StepJournal { return nil }

// Admission is the arm.Admission. Restart starts here: a durable attempt for the
// AttemptRef is replayed or recovered to unknown before any new reserve.
func (b *Bridge) Admission() arm.Admission { return nil }

// Model is the arm.ModelCaller: exactly one attempt per call, results from storage on
// restart.
func (b *Bridge) Model() arm.ModelCaller { return nil }

// FinalizeParent atomically and idempotently records the terminal outcome and, for a
// final, the answer envelope of a parent. A differing repeat is arm.ErrDrift.
func (b *Bridge) FinalizeParent(task arm.TaskKey, out arm.Outcome) error { return errNotImplemented }

// Export reads the finalized parents of a scope through ReadTx.
func Export(store FencedStore, scope string) ([]AnswerRecord, error) {
	return nil, errNotImplemented
}
