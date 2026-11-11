// Package rundb preserves the G3 run database API. Types alias the single evalkit
// implementation; there is no second handle, lock or state machine.
package rundb

import (
	shared "aluna/minerva/experiments/evalkit/rundb"
	"time"
)

type DB = shared.DB
type Funding = shared.Funding
type ResolvedFunding = shared.ResolvedFunding
type StageExposure = shared.StageExposure
type Attribution = shared.Attribution
type AttemptCost = shared.AttemptCost
type State = shared.State
type Billing = shared.Billing
type RunSpec = shared.RunSpec
type RunRow = shared.RunRow
type TaskSpec = shared.TaskSpec
type TaskRow = shared.TaskRow
type AttemptRow = shared.AttemptRow
type AdmitIn = shared.AdmitIn
type Admission = shared.Admission
type FinishIn = shared.FinishIn
type Exposure = shared.Exposure
type SettleResult = shared.SettleResult
type ExecBinding = shared.ExecBinding
type Allocation = shared.Allocation

const (
	StateUnrun            = shared.StateUnrun
	StateRunning          = shared.StateRunning
	StateAccepted         = shared.StateAccepted
	StateFailed           = shared.StateFailed
	StateProtocolError    = shared.StateProtocolError
	StateUnknown          = shared.StateUnknown
	StateRetrievalFailed  = shared.StateRetrievalFailed
	StateBudgetBlocked    = shared.StateBudgetBlocked
	StatusCancelled       = shared.StatusCancelled
	BillingMetered        = shared.BillingMetered
	BillingSubscription   = shared.BillingSubscription
	BillingLocal          = shared.BillingLocal
	AllocOpen             = shared.AllocOpen
	AllocClosed           = shared.AllocClosed
	KindReserve           = shared.KindReserve
	KindSettle            = shared.KindSettle
	KindUnknown           = shared.KindUnknown
	KindReconcile         = shared.KindReconcile
	FundingG3OpenAI       = shared.FundingG3OpenAI
	FundingAnthropic      = shared.FundingAnthropic
	G3TotalCapPico        = shared.G3TotalCapPico
	AnthropicTotalCapPico = shared.AnthropicTotalCapPico
)

var (
	ErrNotDispatchable = shared.ErrNotDispatchable
	ErrLeaseHeld       = shared.ErrLeaseHeld
	ErrFundingMismatch = shared.ErrFundingMismatch
)

func Open(dir string) (*DB, error)                     { return shared.Open(dir) }
func OpenReadOnly(dir string) (*DB, error)             { return shared.OpenReadOnly(dir) }
func USD(p int64) string                               { return shared.USD(p) }
func VerifyAllocation(path string, a Allocation) error { return shared.VerifyAllocation(path, a) }
func SealAllocation(a Allocation, now time.Time) (string, error) {
	return shared.SealAllocation(a, now)
}
func SettleAllocation(s SettleResult, f ResolvedFunding, sha string, now time.Time) error {
	return shared.SettleAllocation(s, f, sha, now)
}
func Attribute(stages []StageExposure) (Attribution, error) { return shared.Attribute(stages) }
