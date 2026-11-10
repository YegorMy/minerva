// Package answer is the G3 answer stage: the g3-answer/1 envelope (C1) with its validator,
// the sealed AnswerPlan over every planned task, the durable executor over rundb and the read
// side. It imports no suite or gold code (boundary R1); the runner is reached only through
// runner.Backend, so tests use a fake generator.
package answer

import (
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/experiments/g3/store"
	"aluna/minerva/runner"
)

// Schema is the envelope version.
const Schema = "g3-answer/1"

// Limits (decisions note, C1).
const (
	MaxQueryBytes   = question.MaxQueryBytes // 2048
	MaxInputBytes   = 64 << 10               // query + context + effective instructions/schema framing
	MaxOutputBytes  = 32 << 10
	MaxAnswerRunes  = 4096
	MaxCitations    = 32
	MaxOutputTokens = 16000
	// FramingBytes is the conservative allowance for the runner's schema framing around the
	// instructions; the full-input check and the reserve applicability both include it.
	FramingBytes = 4 << 10
)

// RendererVersion names the input template; its hash is AnswerPlan.RendererVersionSHA.
const RendererVersion = "g3-answer-input/1"

// DefaultStageCapPico is the $3 answer-stage sub-cap. Seal never raises it.
const DefaultStageCapPico = 3_000_000_000_000

// DefaultBudgetScope and DefaultStage name the answer allocation.
const (
	DefaultBudgetScope = "g3-cal-answer"
	DefaultStage       = "answer"
)

// Output is the g3-answer/1 envelope.
type Output struct {
	Answer    string   `json:"answer"`
	Abstained bool     `json:"abstained"`
	Citations []string `json:"citations"`
}

// TaskState is the durable state of a task (eight distinct states).
type TaskState = rundb.State

const (
	StateUnrun           = rundb.StateUnrun
	StateRunning         = rundb.StateRunning
	StateAccepted        = rundb.StateAccepted
	StateFailed          = rundb.StateFailed
	StateProtocolError   = rundb.StateProtocolError
	StateUnknown         = rundb.StateUnknown
	StateRetrievalFailed = rundb.StateRetrievalFailed
	StateBudgetBlocked   = rundb.StateBudgetBlocked
)

// ProtocolCode is the synthetic error code of a C1 violation, usable in the retry whitelist.
const ProtocolCode runner.ErrorCode = "protocol_error"

// AttemptPolicy is frozen in the plan: at most 2 attempts per task, 600 s per call,
// concurrency 2, retry only for the whitelisted codes with the same request.
type AttemptPolicy struct {
	MaxAttempts int
	Timeout     time.Duration
	Concurrency int
	Backoff     []time.Duration
	Retry       []runner.ErrorCode
}

// DefaultAttemptPolicy is the accepted policy.
func DefaultAttemptPolicy() AttemptPolicy {
	return AttemptPolicy{MaxAttempts: 2, Timeout: 600 * time.Second, Concurrency: 2, Backoff: []time.Duration{2 * time.Second},
		Retry: []runner.ErrorCode{runner.CodeTransport, runner.CodeHTTPStatus, runner.CodeMalformedResponse, runner.CodeMalformedJSON, runner.CodeSchemaViolation, ProtocolCode}}
}

// PlanTask is one sealed row. RequestSHA is the logical request (no TaskID/AttemptID).
type PlanTask struct {
	TaskID                          string
	Cell                            store.CellKey
	Question                        question.OpaqueID
	StoreID, PayloadSHA, RequestSHA ident.SHA256
	RunnerFP                        string
	ReservePico                     int64 // 0 for subscription
	State                           TaskState
	Reason                          ident.Code // retrieval_failed | preflight_oversize for retrieval_failed rows
}

// AnswerPlan is the sealed PLAN.json: all rows, no ItemRef, category or gold.
type AnswerPlan struct {
	PlanID, Policy, InstructionsSHA, SchemaSHA, ProfileSHA, AnswerReserveSHA, CodeSHA, RendererVersionSHA ident.SHA256
	Suite                                                                                                 question.SuitePin
	Attempts                                                                                              AttemptPolicy
	Budget                                                                                                BudgetPin
	Smoke                                                                                                 bool // explicit partial smoke run; never a full cal plan
	Tasks                                                                                                 []PlanTask
}

// BudgetPin is the sealed allocation identity of the plan.
type BudgetPin struct {
	Scope, Stage string
	StageCapPico int64
	CallsCap     int
	Billing      rundb.Billing
}

// Attempt is one durable attempt.
type Attempt struct {
	ID, TaskID string
	N          int
	ClaimSeq   int64
	Status     string
	ErrorCode  runner.ErrorCode
	OutputSHA  ident.SHA256
	Usage      runner.Usage
	Started    time.Time
	Finished   time.Time
}

// SelectedAnswer is the first protocol-valid answer of a task, final.
type SelectedAnswer struct {
	TaskID, AttemptID    string
	OutputSHA, AnswerSHA ident.SHA256
	Output               Output
}

// CellInput names one cell and its store identity.
type CellInput struct {
	Cell    store.CellKey
	StoreID ident.SHA256
}

// BudgetInput is the allocation requested for the answer stage.
type BudgetInput struct {
	Scope, Stage string
	StageCapPico int64
	CallsCap     int
	Billing      rundb.Billing
	LedgerPath   string // aggregate g3-budget ledger; "" writes no allocation line
	TotalCapPico int64  // G3 total (default $40)
}

// PlanInput is everything Seal needs. Queries are safe questions; gold never enters.
type PlanInput struct {
	Suite        question.SuitePin
	Questions    []question.Question
	Cells        []CellInput
	PolicyID     ident.SHA256 // retrieval policy id the records must carry
	Profile      runner.Profile
	ProfileBytes []byte // exact profile settings bytes; their sha is ProfileSHA
	Reserve      []byte // exact AnswerReserve price-table/1 bytes
	Budget       BudgetInput
	Attempts     AttemptPolicy
	CodeSHA      ident.SHA256
	Smoke        bool // allow a partial cell set; sealed into the plan identity
	Now          func() time.Time
}

// Preflight is the read-only result of planning.
type Preflight struct {
	Tasks, Dispatchable, RetrievalFailed, Oversize int
	ReservePico                                    int64 // per call
	WorstCasePico                                  int64 // dispatchable x MaxAttempts x reserve
	StageCapPico                                   int64
}

// RunOptions drives Run.
type RunOptions struct {
	Questions    []question.Question
	ProfileBytes []byte
	Reserve      []byte
	CodeSHA      ident.SHA256
	Suite        question.SuitePin // must equal the sealed plan's pin
	LedgerPath   string            // aggregate ledger holding this run's allocation (metered billing)
	Owner        string
	Concurrency  int // 0 = plan value; never above the plan's
	Now          func() time.Time
	Sleep        func(time.Duration)
	Faults       Faults
}

// Faults are test seams that simulate a crash: Run returns ErrSimulatedCrash at that point
// without recording anything further.
type Faults struct {
	CrashAfterAdmit  func(taskID string) bool // intent is durable, reply not yet recorded
	CrashAfterFinish func(taskID string) bool // reply durable, confirmation lost
	OnFinish         func(taskID string)      // called after every recorded outcome (tests cancel here)
}

// RunReport counts the final state of every planned task.
type RunReport struct {
	Total, Accepted, Failed, ProtocolError, Unknown, Unrun, RetrievalFailed, BudgetBlocked int
	Calls                                                                                  int
	Exposure                                                                               rundb.Exposure
	AllocationState                                                                        string
}
