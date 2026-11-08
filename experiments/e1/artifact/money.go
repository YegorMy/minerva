package artifact

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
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
	intPart, frac, _ := strings.Cut(s, ".")
	frac += strings.Repeat("0", 12-len(frac))
	var v big.Int
	v.SetString(intPart+frac, 10)
	return Money(v.Int64()), nil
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
	if (o > 0 && m > maxMoney-o) || (o < 0 && m < math.MinInt64-o) {
		return 0, formatErr("money overflow")
	}
	return m + o, nil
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
	intPart, frac, _ := strings.Cut(s, ".")
	frac += strings.Repeat("0", 6-len(frac))
	var v big.Int
	v.SetString(intPart+frac, 10)
	*r = Rate(v.Int64()) // USD per 1M tokens * 1e6 == pico-USD per token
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
	var v big.Int
	v.Mul(big.NewInt(tokens), big.NewInt(int64(r)))
	if !v.IsInt64() {
		return 0, formatErr("money overflow")
	}
	return Money(v.Int64()), nil
}
