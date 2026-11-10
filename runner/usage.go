package runner

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strings"
)

// Cost sources.
const (
	CostReported = "reported"
	CostUnknown  = "unknown"
)

// Cost is a provider-reported cost. Amount is a non-negative decimal string, nil when unknown.
type Cost struct {
	Amount   *string `json:"amount"`
	Currency string  `json:"currency,omitempty"`
	Source   string  `json:"source"`
}

// Usage is the accounting of one Run. Pointer fields are nil when unknown; unknown is never
// treated as zero. AdapterAttempts is Minerva's own count of backend attempts and is always
// known (1 per Run in R1, 0 when the request was rejected or cancelled before any call).
type Usage struct {
	AdapterAttempts  int64  `json:"adapter_attempts"`
	ProviderRequests *int64 `json:"provider_requests"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	CacheReadTokens  *int64 `json:"cache_read_tokens"`
	CacheWriteTokens *int64 `json:"cache_write_tokens"`
	ReasoningTokens  *int64 `json:"reasoning_tokens"`
	Cost             Cost   `json:"cost"`
	// CacheWrite1hTokens is the 1h-TTL subset of CacheWriteTokens (the 5m part is the rest).
	// Nil means the provider gave no TTL split.
	CacheWrite1hTokens *int64 `json:"cache_write_1h_tokens,omitempty"`
	// Billing is the billing certainty of this attempt. Nil is legacy: counters are priced as before.
	Billing *BillingBasis `json:"billing,omitempty"`
}

// ErrUsage is wrapped by Aggregate.Add for negative values, malformed cost or overflow.
var ErrUsage = errors.New("runner: invalid usage")

var amountRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,29})(\.[0-9]{1,18})?$`)

// Subtotal sums the known values of one field and counts attempts where it was unknown.
type Subtotal struct {
	Known           int64 `json:"known"`
	UnknownAttempts int64 `json:"unknown_attempts"`
}

// Aggregate accumulates usage over many Runs. Known holds only reported values, so a
// total with UnknownAttempts > 0 is a lower bound, not a total.
type Aggregate struct {
	Attempts         int64    `json:"attempts"`
	ProviderRequests Subtotal `json:"provider_requests"`
	InputTokens      Subtotal `json:"input_tokens"`
	OutputTokens     Subtotal `json:"output_tokens"`
	CacheReadTokens  Subtotal `json:"cache_read_tokens"`
	CacheWriteTokens Subtotal `json:"cache_write_tokens"`
	ReasoningTokens  Subtotal `json:"reasoning_tokens"`
	// UnknownCostAttempts counts attempts whose cost was not reported.
	UnknownCostAttempts int64 `json:"unknown_cost_attempts"`
	// BillingByCertainty counts attempts per billing certainty (attempts with a Billing basis only).
	BillingByCertainty map[BillingCertainty]int64 `json:"billing_by_certainty,omitempty"`

	costs map[string]*costSum
}

type costSum struct {
	sum   *big.Rat
	scale int
}

func usageErr(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrUsage}, a...)...)
}

func addSub(s Subtotal, p *int64) (Subtotal, error) {
	if p == nil {
		if s.UnknownAttempts == math.MaxInt64 {
			return s, usageErr("counter overflow")
		}
		s.UnknownAttempts++
		return s, nil
	}
	if *p < 0 {
		return s, usageErr("negative value")
	}
	if *p > math.MaxInt64-s.Known {
		return s, usageErr("sum overflow")
	}
	s.Known += *p
	return s, nil
}

// Add folds the usage of ONE Run into a (AdapterAttempts is 0 or 1; anything else is an
// error). A zero-attempt usage (request rejected before Generate, or cancelled before it) is
// the identity: it adds no unknown observations, and it is an error if it carries any
// non-zero usage. Add is atomic: on error a is unchanged.
func (a *Aggregate) Add(u Usage) error {
	if u.AdapterAttempts < 0 || u.AdapterAttempts > 1 {
		return usageErr("Add takes the usage of a single Run (0 or 1 attempts)")
	}
	if u.AdapterAttempts == 0 {
		for _, p := range []*int64{u.ProviderRequests, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.ReasoningTokens, u.CacheWrite1hTokens} {
			if p != nil && *p != 0 {
				return usageErr("non-zero usage without an attempt")
			}
		}
		if u.Cost.Amount != nil {
			return usageErr("cost without an attempt")
		}
		return nil
	}
	if u.AdapterAttempts > math.MaxInt64-a.Attempts {
		return usageErr("attempts overflow")
	}
	if err := u.Billing.Validate(); err != nil {
		return err
	}
	if h := u.CacheWrite1hTokens; h != nil && (*h < 0 || u.CacheWriteTokens == nil || *h > *u.CacheWriteTokens) {
		return usageErr("cache_write_1h_tokens must be within 0..cache_write_tokens")
	}
	n := *a
	n.Attempts += u.AdapterAttempts
	if u.Billing != nil {
		n.BillingByCertainty = make(map[BillingCertainty]int64, len(a.BillingByCertainty)+1)
		for k, v := range a.BillingByCertainty {
			n.BillingByCertainty[k] = v
		}
		if n.BillingByCertainty[u.Billing.Certainty] == math.MaxInt64 {
			return usageErr("counter overflow")
		}
		n.BillingByCertainty[u.Billing.Certainty]++
	}
	var err error
	for _, f := range []struct {
		dst *Subtotal
		v   *int64
	}{{&n.ProviderRequests, u.ProviderRequests}, {&n.InputTokens, u.InputTokens}, {&n.OutputTokens, u.OutputTokens}, {&n.CacheReadTokens, u.CacheReadTokens}, {&n.CacheWriteTokens, u.CacheWriteTokens}, {&n.ReasoningTokens, u.ReasoningTokens}} {
		if *f.dst, err = addSub(*f.dst, f.v); err != nil {
			return err
		}
	}
	// cost
	var amount *big.Rat
	scale := 0
	if u.Cost.Amount != nil {
		if u.Cost.Source != CostReported || u.Cost.Currency == "" || !amountRE.MatchString(*u.Cost.Amount) {
			return usageErr("malformed cost")
		}
		amount, _ = new(big.Rat).SetString(*u.Cost.Amount)
		if i := strings.IndexByte(*u.Cost.Amount, '.'); i >= 0 {
			scale = len(*u.Cost.Amount) - i - 1
		}
	} else {
		if n.UnknownCostAttempts == math.MaxInt64 {
			return usageErr("counter overflow")
		}
		n.UnknownCostAttempts++
	}
	if amount != nil {
		n.costs = make(map[string]*costSum, len(a.costs)+1)
		for k, v := range a.costs {
			n.costs[k] = &costSum{sum: new(big.Rat).Set(v.sum), scale: v.scale}
		}
		c := n.costs[u.Cost.Currency]
		if c == nil {
			if len(n.costs) >= 16 {
				return usageErr("too many currencies")
			}
			c = &costSum{sum: new(big.Rat)}
			n.costs[u.Cost.Currency] = c
		}
		c.sum.Add(c.sum, amount)
		if scale > c.scale {
			c.scale = scale
		}
	}
	*a = n
	return nil
}

// CostTotals returns the known cost per currency as exact decimal strings. Attempts with
// unknown cost (UnknownCostAttempts) are not included.
func (a *Aggregate) CostTotals() map[string]string {
	out := make(map[string]string, len(a.costs))
	keys := make([]string, 0, len(a.costs))
	for k := range a.costs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out[k] = a.costs[k].sum.FloatString(a.costs[k].scale)
	}
	return out
}

// sanitized drops negative pointers (treated as unknown) and normalises cost.
func (u Usage) sanitized() Usage {
	fix := func(p *int64) *int64 {
		if p == nil || *p < 0 {
			return nil
		}
		v := *p
		return &v
	}
	u.ProviderRequests, u.InputTokens, u.OutputTokens = fix(u.ProviderRequests), fix(u.InputTokens), fix(u.OutputTokens)
	u.CacheReadTokens, u.CacheWriteTokens, u.ReasoningTokens = fix(u.CacheReadTokens), fix(u.CacheWriteTokens), fix(u.ReasoningTokens)
	u.CacheWrite1hTokens = fix(u.CacheWrite1hTokens)
	if u.CacheWrite1hTokens != nil && (u.CacheWriteTokens == nil || *u.CacheWrite1hTokens > *u.CacheWriteTokens) {
		u.CacheWrite1hTokens = nil // a TTL subset above its total (or without one) is not trusted
	}
	if u.Billing != nil {
		if u.Billing.Validate() != nil {
			u.Billing = &BillingBasis{Certainty: BillingUncertain, Evidence: EvidenceInvalidBasis}
		} else {
			b := *u.Billing
			u.Billing = &b
		}
	}
	if u.Cost.Amount == nil || u.Cost.Source != CostReported || u.Cost.Currency == "" || !amountRE.MatchString(*u.Cost.Amount) {
		u.Cost = Cost{Source: CostUnknown}
	} else {
		a := *u.Cost.Amount
		u.Cost.Amount = &a
	}
	return u
}
