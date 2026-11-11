package armdb

import (
	"errors"
	"time"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/runner"
)

// ChildKind is the rundb task kind of one child model step.
const ChildKind = "arm-model-step"

var errNotImplemented = errors.New("armdb: not implemented")

// Config wires one bridge. The arm tables are created by Init with a constant
// CREATE TABLE IF NOT EXISTS (arm_parent, arm_obs, arm_handle, arm_final), never by
// opening a G3 run.db.
type Config struct {
	DB RunDB
	// Scope is the rundb budget scope of the cell (one allocation per cell).
	Scope   string
	Backend runner.Backend
	Timeout time.Duration
	Now     func() time.Time
	// ProfileID is passed to ReserveBound.
	ProfileID string
	// ReserveBound returns a conservative per-attempt reserve in pico-USD from the
	// profile, the actual input size in bytes (as passed to Admission.Admit) and the
	// profile's max output. It never sees a request. The input-size limit itself is
	// arm.Limits.MaxModelInputBytes, enforced by the executor before Admit.
	ReserveBound func(profileID string, inputBytes, maxOutput int) (int64, error)
	// Hook is the crash-injection seam. Points: "bridge.after_admit" (attempt running,
	// backend not yet called), "bridge.before_finish" (backend returned, nothing
	// finished), "bridge.after_finish", and around every arm commit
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
	Task        arm.TaskKey
	QID         string
	Outcome     arm.TerminalOutcome
	Envelope    []byte // empty unless Outcome == final
	EnvelopeSHA string
	// Provenance only: the child decision that produced the final; never an alias of it.
	SourceChildTask string
	SourceAttempt   string
}

// Bridge implements arm.StepJournal, arm.Admission and arm.ModelCaller over rundb plus
// attempt.RunTask (Retry=nil: the executor owns retries).
type Bridge struct{}

// NewBridge validates cfg and returns a bridge.
func NewBridge(cfg Config) (*Bridge, error) { return nil, errNotImplemented }

// Init creates the arm tables (idempotent).
func (b *Bridge) Init() error { return errNotImplemented }

// Seal creates the scheduled parents (the denominator) idempotently.
func (b *Bridge) Seal(parents []ParentSpec) error { return errNotImplemented }

// Journal is the durable arm.StepJournal.
func (b *Bridge) Journal() arm.StepJournal { return nil }

// Admission is the arm.Admission. Restart starts here: the durable attempt for the
// AttemptRef is read first (finished: replay; running: recovered to unknown), and only
// then, if there is none, is a new attempt admitted.
func (b *Bridge) Admission() arm.Admission { return nil }

// Model is the arm.ModelCaller: exactly one attempt per call; results come from storage
// on restart.
func (b *Bridge) Model() arm.ModelCaller { return nil }

// FinalizeParent atomically and idempotently records the terminal outcome and, for a
// final, the answer envelope of a parent. A differing repeat is arm.ErrDrift.
func (b *Bridge) FinalizeParent(task arm.TaskKey, out arm.Outcome) error { return errNotImplemented }

// Export reads the finalized parents of a scope (db may be an OpenReadOnly handle).
func Export(db RunDB, scope string) ([]AnswerRecord, error) { return nil, errNotImplemented }
