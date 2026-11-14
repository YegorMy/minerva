// Package money owns exact pico-USD arithmetic and per-attempt accounting.
package money

import (
	"errors"
	"math"
	"math/big"
	"regexp"
)

var decimalRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,29})(\.[0-9]{1,18})?$`)

// ParseUSD converts non-negative decimal USD to pico-USD. It accepts at most 30
// integer and 18 fractional digits. Nonzero digits beyond the 12th fractional
// place require roundUp; the result must fit int64. Errors contain no input.
func ParseUSD(s string, roundUp bool) (int64, error) {
	m := decimalRE.FindStringSubmatch(s)
	if m == nil {
		return 0, errors.New("not a plain decimal amount")
	}
	whole, frac := m[1], ""
	if len(m[2]) > 1 {
		frac = m[2][1:]
	}
	for len(frac) < 12 {
		frac += "0"
	}
	head, tail := frac[:12], frac[12:]
	n, _ := new(big.Int).SetString(whole+head, 10) // whole*1e12 + head
	if tail != "" {
		if t, _ := new(big.Int).SetString(tail, 10); t.Sign() != 0 {
			if !roundUp {
				return 0, errors.New("more than 12 fractional digits")
			}
			n.Add(n, big.NewInt(1))
		}
	}
	if !n.IsInt64() {
		return 0, errors.New("amount too large")
	}
	return n.Int64(), nil
}

// Add returns the exact sum, or false on signed int64 overflow.
func Add(a, b int64) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, true
}

// Multiply returns the exact product, or false on signed int64 overflow.
func Multiply(a, b int64) (int64, bool) {
	var v big.Int
	v.Mul(big.NewInt(a), big.NewInt(b))
	if !v.IsInt64() {
		return 0, false
	}
	return v.Int64(), true
}

// MulAdd accumulates a non-negative token count and rate without overflow.
func MulAdd(acc, n, rate int64) (int64, bool) {
	if n < 0 || rate < 0 {
		return 0, false
	}
	product, ok := Multiply(n, rate)
	if !ok {
		return 0, false
	}
	return Add(acc, product)
}
