// Package rundb stores one experimental run's tasks and durable attempts.
// The run's caps and money ledger share the attempt transaction. Different run.db
// files have independent budgets; reports only read their accounting.
package rundb

import (
	"errors"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/money"
	"github.com/YegorMy/minerva/runner"
)

// State is the durable state of a task. Queued remote work retains its open reserve.
type State string

const (
	StateUnrun           State = "unrun"
	StateRunning         State = "running"
	StateQueued          State = "queued"
	StateAccepted        State = "accepted"
	StateFailed          State = "failed"
	StateProtocolError   State = "protocol_error"
	StateUnknown         State = "unknown"
	StateRetrievalFailed State = "retrieval_failed"
	StateBudgetBlocked   State = "budget_blocked"
)

// Attempt statuses beyond the task states.
const StatusCancelled = "cancelled" // never dispatched: no provider request was made

// Billing says how a call is paid for.
type Billing = money.Billing

const (
	BillingMetered      = money.BillingMetered
	BillingSubscription = money.BillingSubscription
	BillingLocal        = money.BillingLocal
)

// Ledger kinds.
const (
	KindReserve   = "reserve"
	KindSettle    = "settle"
	KindUnknown   = "unknown"
	KindReconcile = "reconcile"
)

var (
	// ErrNotDispatchable: the task is in a state, or out of attempts, that admission refuses.
	ErrNotDispatchable = errors.New("rundb: task is not dispatchable")
	// ErrLeaseHeld: another live owner holds the run lease.
	ErrLeaseHeld = errors.New("rundb: run lease is held")
)

// RunSpec is the immutable identity and caps of one budget scope inside a run.db. It is
// compared byte for byte on every later EnsureRun: any difference is identity_drift.
type RunSpec struct {
	Scope        string // budget scope, also the run row id
	Kind         string // answer | judge
	PlanSHA      ident.SHA256
	StageCapPico int64 // metered ceiling: settled + unknown + open reserves + new <= cap
	CallsCap     int   // total non-cancelled attempts in the scope (all versions share it)
	Billing      Billing
	MaxAttempts  int      // per task
	Retry        []string // frozen whitelist of error codes that may be retried (same request)
	Extra        string   // caller identity text (profile, prompt, reserve table...)
}

// RunRow is a stored scope.
type RunRow struct {
	RunSpec
	InstanceID string
	LeaseOwner string
}

// TaskSpec registers one planned task.
type TaskSpec struct {
	TaskID, Kind, Scope, Cell, QID string
	RequestSHA                     ident.SHA256
	State                          State // unrun, or retrieval_failed for tasks that are never dispatched
}

// TaskRow is a stored task.
type TaskRow struct {
	TaskSpec
	ClaimSeq          int64
	SelectedAttemptID string
	SelectedOutputSHA ident.SHA256
}

// AttemptRow is a stored attempt.
type AttemptRow struct {
	ID, TaskID    string
	N             int
	ClaimSeq      int64
	RunnerFP      string
	Status        string
	ErrorCode     string
	OutputSHA     ident.SHA256
	OutputJSON    string
	Usage         runner.Usage
	ReservePico   int64
	LateResultSHA ident.SHA256
	Started       time.Time
	Finished      time.Time
}

// AdmitIn asks for one dispatch of a task.
type AdmitIn struct {
	TaskID      string
	RunnerFP    string
	ReservePico int64 // 0 for subscription / local billing
	Now         time.Time
}

// Admission is a granted dispatch.
type Admission struct {
	AttemptID string
	N         int
	ClaimSeq  int64
}

// FinishIn records the outcome of an admitted attempt.
type FinishIn struct {
	AttemptID  string
	ClaimSeq   int64
	Status     string // accepted | failed | protocol_error | unknown | cancelled
	ErrorCode  string
	OutputSHA  ident.SHA256
	OutputJSON string
	Usage      runner.Usage
	CostPico   int64
	CostKnown  bool
	Now        time.Time
}

// Exposure is the money held or spent in a scope, in pico-USD.
type Exposure = money.Exposure
