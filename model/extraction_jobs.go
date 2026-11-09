package model

// RFC-014 P2.1: reason-carrying errors and small helpers for the jobs core. Additive: the
// P2.0 types and hashes are untouched.

import "errors"

// P2.1 reason codes (decisions §1: ledger policy pin and cap conventions).
const (
	ReasonLedgerPolicyMismatch ReasonCode = "ledger_policy_mismatch"
	ReasonBudgetInvalid        ReasonCode = "budget_invalid"
	ReasonClaimHeld            ReasonCode = "claim_held"
	ReasonClaimReleased        ReasonCode = "claim_released" // the holder explicitly released an accepted, unselected result
)

// ReasonError attaches a durable reason code to one of the error classes (ErrDenied,
// ErrConflict, ErrInvalid, ErrStale, ...). errors.Is(err, class) keeps working.
type ReasonError struct {
	Reason ReasonCode
	Err    error
}

func (e *ReasonError) Error() string { return e.Err.Error() + " (" + string(e.Reason) + ")" }
func (e *ReasonError) Unwrap() error { return e.Err }

// Reasoned wraps class with a reason code.
func Reasoned(class error, r ReasonCode) error { return &ReasonError{Reason: r, Err: class} }

// ReasonOf returns the reason code carried by err (including a StaleError), or "".
func ReasonOf(err error) ReasonCode {
	var re *ReasonError
	if errors.As(err, &re) {
		return re.Reason
	}
	var se *StaleError
	if errors.As(err, &se) {
		return se.Reason
	}
	return ""
}

// EpochRoot is the artifact root that links a body to one (WorkKey, Epoch).
func EpochRoot(we WorkEpoch) ArtifactRoot {
	return ArtifactRoot{Kind: "epoch", ID: we.WorkKey + ":" + itoa(we.Epoch)}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
