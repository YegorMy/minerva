package model

import (
	"github.com/YegorMy/minerva/runner"
)

// BudgetLimits are the caps of a job; the sum is taken over the whole LedgerID. A nil cap means
// "this dimension is not limited"; zero and negative caps are invalid (zero never means
// unlimited). MaxCallsPerWork is mandatory and positive.
type BudgetLimits struct {
	Mode               string `json:"mode"` // subscription|metered
	MaxCalls           *int64 `json:"max_calls,omitempty"`
	MaxMeteredPico     *int64 `json:"max_metered_pico,omitempty"`
	MaxUnknownAttempts *int64 `json:"max_unknown_attempts,omitempty"`
	MaxCallsPerWork    int    `json:"max_calls_per_work"`
}

// Cap returns a pointer to v, for building BudgetLimits literals.
func Cap(v int64) *int64 { return &v }

func capEq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Equal compares two policies by value (nil only equals nil).
func (l BudgetLimits) Equal(o BudgetLimits) bool {
	return l.Mode == o.Mode && l.MaxCallsPerWork == o.MaxCallsPerWork &&
		capEq(l.MaxCalls, o.MaxCalls) && capEq(l.MaxMeteredPico, o.MaxMeteredPico) && capEq(l.MaxUnknownAttempts, o.MaxUnknownAttempts)
}

// Budget modes.
const (
	BudgetSubscription = "subscription"
	BudgetMetered      = "metered"
)

// Validate checks the mode rules: a present cap must be positive; subscription requires a call
// cap and cannot enforce a USD cap; metered requires a USD cap and cannot enforce a call cap.
func (l BudgetLimits) Validate() error {
	if l.MaxCallsPerWork <= 0 {
		return invalid("budget: max_calls_per_work must be positive")
	}
	for _, c := range []*int64{l.MaxCalls, l.MaxMeteredPico, l.MaxUnknownAttempts} {
		if c != nil && *c <= 0 {
			return invalid("budget: a present cap must be positive (omit it for unlimited)")
		}
	}
	switch l.Mode {
	case BudgetSubscription:
		if l.MaxCalls == nil || l.MaxMeteredPico != nil {
			return invalid("budget: subscription needs max_calls and cannot enforce max_metered_pico")
		}
	case BudgetMetered:
		if l.MaxMeteredPico == nil || l.MaxCalls != nil {
			return invalid("budget: metered needs max_metered_pico and cannot enforce max_calls")
		}
	default:
		return invalid("budget: mode %q", l.Mode)
	}
	return nil
}

// LedgerTotals are the three separate streams (never mixed) summed over one LedgerID.
type LedgerTotals struct {
	SubscriptionCalls   int64 `json:"subscription_calls"`
	MeteredPicoUSD      int64 `json:"metered_pico_usd"`      // known cost only
	UnknownAttempts     int64 `json:"unknown_attempts"`      // lower bound, not a sum of cost
	OpenReservedPico    int64 `json:"open_reserved_pico"`    // reserves without settle
	UnknownReservedPico int64 `json:"unknown_reserved_pico"` // never released automatically
}

// Admit is the pure admission rule: "" admits one more call, otherwise the reason. A metered
// job without a known price fails closed (budget_unknown); a subscription job needs no price.
// Unknown reserves stay counted against the metered cap and unknown attempts against their cap.
func (l BudgetLimits) Admit(t LedgerTotals, callsOnThisWork int, priceKnown bool, reservePico int64) ReasonCode {
	if l.Validate() != nil || reservePico < 0 || callsOnThisWork < 0 || t.SubscriptionCalls < 0 || t.MeteredPicoUSD < 0 ||
		t.UnknownAttempts < 0 || t.OpenReservedPico < 0 || t.UnknownReservedPico < 0 {
		return ReasonBudgetUnknown
	}
	if l.Mode == BudgetMetered && !priceKnown {
		return ReasonBudgetUnknown
	}
	if callsOnThisWork >= l.MaxCallsPerWork {
		return ReasonBudgetExhausted
	}
	if l.MaxCalls != nil && t.SubscriptionCalls >= *l.MaxCalls { // spent+1 > cap without overflow
		return ReasonBudgetExhausted
	}
	if l.MaxUnknownAttempts != nil && t.UnknownAttempts >= *l.MaxUnknownAttempts {
		return ReasonBudgetExhausted
	}
	if l.Mode == BudgetMetered {
		used := t.MeteredPicoUSD
		for _, n := range []int64{t.OpenReservedPico, t.UnknownReservedPico, reservePico} {
			if n > *l.MaxMeteredPico-used { // saturating: used+n > cap, never wraps (all operands >= 0)
				return ReasonBudgetExhausted
			}
			used += n
		}
	}
	return ""
}

// LedgerEntry is one append-only ledger row.
type LedgerEntry struct {
	LedgerID, JobID, AttemptID, PriceTableID string
	Kind                                     string // reserve|settle|unknown|reconcile
	SubscriptionCalls                        int64
	MeteredPicoUSD                           *int64
	ReservedPicoUSD                          int64
	UnknownUSD                               bool
	Usage                                    runner.Usage
}

// Ledger entry kinds.
const (
	LedgerReserve   = "reserve"
	LedgerSettle    = "settle"
	LedgerUnknown   = "unknown"
	LedgerReconcile = "reconcile"
)

// ReconcileRequest is the operator decision on an unknown attempt.
type ReconcileRequest struct {
	OperationID         string // stable idempotency key; identical repeat is a replay, a different decision under it a conflict
	LedgerID, AttemptID string
	ExpectedKind        string // expected last state of the attempt (CAS), usually unknown
	ExpectedSeq         int64
	Decision            string // known_cost|no_call|still_unknown
	MeteredPicoUSD      *int64
	SubscriptionCalls   int64
	Evidence, Reason    string
}

// Reconcile decisions.
const (
	ReconcileKnownCost    = "known_cost"
	ReconcileNoCall       = "no_call"
	ReconcileStillUnknown = "still_unknown"
)

// Validate checks the request shape.
func (r ReconcileRequest) Validate() error {
	if r.OperationID == "" || r.LedgerID == "" || r.AttemptID == "" || r.ExpectedKind == "" || r.ExpectedSeq < 1 {
		return invalid("reconcile: operation id, ledger, attempt, expected kind and seq are required")
	}
	if r.Reason == "" {
		return invalid("reconcile: a reason is required")
	}
	if r.SubscriptionCalls < 0 {
		return invalid("reconcile: negative calls")
	}
	switch r.Decision {
	case ReconcileKnownCost:
		if r.MeteredPicoUSD == nil || *r.MeteredPicoUSD < 0 {
			return invalid("reconcile: known_cost needs a non-negative cost")
		}
	case ReconcileNoCall:
		if r.MeteredPicoUSD != nil && *r.MeteredPicoUSD != 0 || r.SubscriptionCalls != 0 {
			return invalid("reconcile: no_call carries no cost or calls")
		}
	case ReconcileStillUnknown:
		if r.MeteredPicoUSD != nil {
			return invalid("reconcile: still_unknown carries no cost")
		}
	default:
		return invalid("reconcile: decision %q", r.Decision)
	}
	return nil
}

// ReconcileResult reports the appended row.
type ReconcileResult struct {
	Seq      int64
	Replayed bool
}
