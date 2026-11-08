// Package answerexec executes the E1 answer stage (W3): one model call per planned case
// (harness.CaseKey), with a durable attempt journal, shared-budget accounting, resume and a
// frozen denominator. It never changes the prepared request (harness.PrepareAnswer) or the
// validation (PreparedAnswer.Validate) and has its own run schema; it does not reuse the
// extraction segment/task semantics of package extract.
//
// Outcomes per planned Key (see Status): accepted, failed, protocol_error, unknown, unrun.
// A protocol error (the model's output failed Validate, including ErrDuplicateCitation) is
// not a semantic failure and not an abstention; it is recorded per attempt and, like a
// schema violation in extraction, may be retried within MaxAttempts. The first valid answer
// is accepted and its task is never called again; there is no best-of.
package answerexec

import (
	"context"
	"errors"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/experiments/e1/harness"
	"aluna/minerva/runner"
	runnerconfig "aluna/minerva/runner/config"
)

// Schemas and file names.
const (
	RunSchema     = "e1-answer-run/1"
	PlanSchema    = "e1-answer-plan/1"
	JournalSchema = "e1-answer-journal/1"

	RunName     = "ANSWER-RUN.json"
	PlanName    = "ANSWER-PLAN.json"
	JournalName = "answer-journal.jsonl"
	DiagName    = "answer-diagnostics.jsonl"
)

// Defaults of Options.
const (
	DefaultMaxAttempts = 3
	DefaultTimeout     = 300 * time.Second
	DefaultConcurrency = 2
)

// ErrNotImplemented marks checkpoint stubs.
var ErrNotImplemented = errors.New("answerexec: not implemented")

// ErrPlanMismatch is returned (wrapping artifact.ErrFormat) when an existing run directory
// differs from the supplied plan, freeze, settings, profile, price or ledger policy.
var ErrPlanMismatch = errors.New("answerexec: run directory does not match the supplied plan")

// Task is one planned case. Packed and Question are exactly what harness.PrepareAnswer
// receives; Current is the scoped source snapshot used by Validate.
type Task struct {
	Key        harness.CaseKey
	Question   string
	Packed     harness.Packed
	ContextIDs []string
	Current    *harness.Snapshot
}

// Options configures Run. Everything that changes what is asked, of whom, or what it costs
// is part of the immutable run identity; resume refuses any difference.
type Options struct {
	RunDir string

	// FreezeSHA256 identifies the experiment freeze (G2 manifest) this run executes.
	FreezeSHA256 string
	// Stage names the budget stage in the shared ledger (for example "w3-answers").
	Stage string

	// RunnerSettings are the exact bytes of the runner settings file; they are hashed into
	// the run identity and parsed with runner/config (never re-read from disk).
	RunnerSettings []byte
	// ExpectedProfile is the backend profile the run is pinned to; a backend whose
	// Profile() differs (kind, model, revision, adapter, schema mode, limits) is refused.
	ExpectedProfile runner.Profile
	// PriceTable is the exact e1-price-table/1 bytes; PriceKey is "<provider>/<model>" and
	// must match the configured route (same binding rule as package extract).
	PriceTable []byte
	PriceKey   string

	// Budget: shared ledger path and the USD ceiling for metered billing. Backends whose
	// Profile.Kind ends in "-cli" use subscription billing instead (no USD reservation).
	LedgerPath           string
	CeilingUSD           string
	SubscriptionMaxCalls int // per stage; 0 = no cap

	Tasks []Task

	MaxAttempts int           // per task, counting protocol errors and unknown outcomes; default 3
	Timeout     time.Duration // per call; default 300s
	Concurrency int           // default 2
	// Backoff before retrying after 408/409/429/5xx, transport or unknown outcomes; the k-th
	// wait of a task (counted across resumes) uses Backoff[min(k, len-1)]. Default 10s, 30s, 90s.
	Backoff []time.Duration

	AllowHosted bool
	// RetryNonRetryable lets a resume retry tasks whose last attempt failed non-retryably.
	RetryNonRetryable bool

	// Backend overrides the backend built from RunnerSettings (tests); it must still match
	// ExpectedProfile. RunnerOptions are passed to runner/config.New otherwise.
	Backend       runner.Backend
	RunnerOptions runnerconfig.Options
	Now           func() time.Time
}

// Report counts what one invocation did. It never contains answer text.
type Report struct {
	RunID            string
	Tasks            int
	AlreadyAccepted  int
	StoppedNonRetry  int
	Exhausted        int
	Attempted        int
	Accepted         int
	ProtocolErrors   int
	Failed           int
	Unknown          int
	Cancelled        int
	ResolvedDangling int
	BudgetBlocked    bool
	NotDispatched    int
	TornTail         *artifact.TornTail
}

// Run executes or resumes the plan. It writes the immutable run descriptor and plan on
// first use, refuses any mismatch on resume (ErrPlanMismatch), resolves attempts left
// dangling by a crash as unknown/unresolved_after_restart (their reservation is kept),
// verifies every accepted answer before dispatching anything, and then runs the remaining
// tasks with bounded concurrency. Ledger errors are fatal only after the model result is
// durable. It returns the Report even when it returns an error.
func Run(ctx context.Context, o Options) (*Report, error) { return nil, ErrNotImplemented }

// Status is the terminal state of one planned Key (the frozen denominator).
type Status string

// Task statuses.
const (
	StatusAccepted      Status = "accepted"       // first valid answer stored
	StatusFailed        Status = "failed"         // last attempt failed in the runner (HTTP, refusal, truncation, schema, ...)
	StatusProtocolError Status = "protocol_error" // last OK output failed Validate (ErrorClass says why)
	StatusUnknown       Status = "unknown"        // last attempt outcome unknown (incl. unresolved_after_restart)
	StatusUnrun         Status = "unrun"          // no terminal attempt (never started, or cancelled before a result)
)

// Result is the public, blinding-safe view of one planned Key. It carries no question,
// payload or memory text. Answer is set only for StatusAccepted.
type Result struct {
	Key             harness.CaseKey
	Status          Status
	ErrorClass      string // runner error code, "invalid_answer", "duplicate_citation", "unresolved_after_restart", ...
	HTTPStatus      *int
	Attempts        int
	AcceptedAttempt string
	Answer          *harness.Answer
	AnswerSHA256    string
	Usage           runner.Usage // of the accepted attempt, else of the last terminal attempt
	Cost            artifact.CostRecord
}

// Results reads a run directory read-only and returns one Result per planned Key, in plan
// order. It verifies the descriptor, plan hash, journal and every accepted answer file
// (bounded, symlink-free reads); any defect is an error, never a silently missing result.
func Results(runDir string) ([]Result, error) { return nil, ErrNotImplemented }

// ResultsLimits are per-file byte limits for Results.
type ResultsLimits struct {
	JournalBytes, PlanBytes, AnswerBytes int64
}

// ResultsWithLimits is Results with explicit limits (enforced before parsing).
func ResultsWithLimits(runDir string, lim ResultsLimits) ([]Result, error) {
	return nil, ErrNotImplemented
}

// Summary describes a run directory without any answer text.
type Summary struct {
	RunID             string
	Planned           int
	ByStatus          map[Status]int
	ByErrorClass      map[string]int
	ByHTTPStatus      map[string]int // "class/status"
	AttemptsStarted   int
	Dangling          int
	InputTokens       runner.Subtotal
	OutputTokens      runner.Subtotal
	KnownUSD          string
	UnknownCost       int
	SubscriptionCalls int
	AccountingErrors  int
	RetryBackoffs     int
}

// Summarize builds a Summary from a run directory.
func Summarize(runDir string) (*Summary, error) { return nil, ErrNotImplemented }
