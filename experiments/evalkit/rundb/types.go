// Package rundb is the durable execution store of one experimental run: a separate SQLite run.db with
// run, task, attempt and ledger tables. It carries the claim_seq fence, attempt policy,
// admission against a stage cap and a calls cap, unknown-outcome reserves and the allocation
// lifecycle (open -> closed). It never contacts a model and never imports retrieval, answer
// or judge code. The aggregate g3-budget ledger receives only allocation and settlement
// lines, written by SealAllocation and SettleAllocation.
package rundb

import (
	"errors"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/runner"
)

// State is the durable state of a task. All eight are distinct.
type State string

const (
	StateUnrun           State = "unrun"
	StateRunning         State = "running"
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
type Billing string

const (
	BillingMetered      Billing = "metered"
	BillingSubscription Billing = "subscription"
	BillingLocal        Billing = "local"
)

// Allocation states.
const (
	AllocOpen   = "open"
	AllocClosed = "closed"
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
	AllocationID string
	StageCapPico int64 // metered ceiling: settled + unknown + open reserves + new <= cap
	CallsCap     int   // total non-cancelled attempts in the scope (all versions share it)
	Billing      Billing
	MaxAttempts  int      // per task
	Retry        []string // frozen whitelist of error codes that may be retried (same request)
	Extra        string   // caller identity text (profile, prompt, reserve table...)
	Funding      Funding  // zero or g3-openai: legacy (not part of the identity); anthropic: resolved and compared byte for byte
}

// RunRow is a stored scope.
type RunRow struct {
	RunSpec
	AllocationState string
	InstanceID      string
	LeaseOwner      string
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
type Exposure struct {
	SettledPico        int64
	UnknownReservePico int64
	OpenReservePico    int64
}

// Total is settled + unknown + open.
func (e Exposure) Total() int64 { return e.SettledPico + e.UnknownReservePico + e.OpenReservePico }

// SettleResult is what closing an allocation releases.
type SettleResult struct {
	AllocationID string
	Exposure
	ReleasedPico int64
	Newly        bool            // false when the allocation was already closed
	Funding      ResolvedFunding // the funding recorded in the scope identity (zero for legacy G3 scopes)
}

// ExecBinding pins the one canonical execution DB of an allocation.
type ExecBinding struct {
	CanonicalRoot string
	RunDBID       string
	InstanceID    string
	ParentPlanID  ident.SHA256
}

// Allocation is an aggregate-ledger allocation for one scope and stage. Funding names the one
// ledger the allocation lives in; its zero value is the legacy G3 behaviour.
type Allocation struct {
	Scope, Stage string
	CapPico      int64
	CallsCap     int
	Binding      ExecBinding
	Funding      Funding
}

// Funding defaults and g3-allocation domains are retained legacy compatibility policy.
// New benchmark funding policies require their own sealed contract.
