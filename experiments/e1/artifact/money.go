package artifact

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/YegorMy/minerva/money"
)

// Money is an exact amount in pico-USD (1e-12 USD) held in an int64; no floating point is
// used for money anywhere. Its decimal string form has at most 12 fractional digits and the
// integer part is below 1e6 USD, so budget arithmetic is exact and cannot silently overflow.
type Money int64

const (
	picoPerUSD = int64(1_000_000_000_000)
	maxMoney   = Money(math.MaxInt64)
)

var moneyRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})(\.[0-9]{1,12})?$`)

// ParseMoney parses a canonical-or-padded non-negative decimal USD string.
func ParseMoney(s string) (Money, error) {
	if !moneyRE.MatchString(s) {
		return 0, formatErr("bad USD amount")
	}
	n, err := money.ParseUSD(s, false)
	if err != nil {
		return 0, formatErr("bad USD amount")
	}
	return Money(n), nil
}

// MustMoney is ParseMoney for constants in tests and code.
func MustMoney(s string) Money {
	m, err := ParseMoney(s)
	if err != nil {
		panic(err)
	}
	return m
}

// String is the minimal decimal form: "0", "0.5", "12.000001".
func (m Money) String() string {
	neg := ""
	v := int64(m)
	if v < 0 {
		neg, v = "-", -v
	}
	s := fmt.Sprintf("%d", v/picoPerUSD)
	if f := v % picoPerUSD; f != 0 {
		s += strings.TrimRight(fmt.Sprintf(".%012d", f), "0")
	}
	return neg + s
}

// Add returns m+o or an error on overflow.
func (m Money) Add(o Money) (Money, error) {
	n, ok := money.Add(int64(m), int64(o))
	if !ok {
		return 0, formatErr("money overflow")
	}
	return Money(n), nil
}

// Rate is a price in pico-USD per token, parsed from a USD-per-1M-tokens JSON number with at
// most 6 decimals (so it is an exact integer).
type Rate int64

var rateRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})(\.[0-9]{1,6})?$`)

// UnmarshalJSON reads a plain decimal JSON number (no exponent).
func (r *Rate) UnmarshalJSON(b []byte) error {
	s := string(b)
	if !rateRE.MatchString(s) {
		return formatErr("bad price")
	}
	n, err := money.ParseUSD(s, false)
	if err != nil {
		return formatErr("bad price")
	}
	*r = Rate(n / 1_000_000) // USD per 1M tokens * 1e6 == pico-USD per token
	return nil
}

// MarshalJSON writes the per-1M decimal number in minimal form.
func (r Rate) MarshalJSON() ([]byte, error) {
	s := fmt.Sprintf("%d", int64(r)/1_000_000)
	if f := int64(r) % 1_000_000; f != 0 {
		s += strings.TrimRight(fmt.Sprintf(".%06d", f), "0")
	}
	return []byte(s), nil
}

// Cost returns tokens*rate exactly.
func (r Rate) Cost(tokens int64) (Money, error) {
	if tokens < 0 {
		return 0, formatErr("negative tokens")
	}
	n, ok := money.Multiply(tokens, int64(r))
	if !ok {
		return 0, formatErr("money overflow")
	}
	return Money(n), nil
}
