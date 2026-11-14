package money

import (
	"math"
	"testing"
)

func TestExactArithmeticBounds(t *testing.T) {
	for _, c := range []struct {
		in   string
		up   bool
		want int64
		bad  bool
	}{
		{"0.0000000000011", true, 2, false},
		{"0.0000000000011", false, 0, true},
		{"9223372.036854775807", false, math.MaxInt64, false},
		{"9223372.0368547758071", true, 0, true},
	} {
		n, err := ParseUSD(c.in, c.up)
		if n != c.want || (err != nil) != c.bad {
			t.Fatalf("ParseUSD %s: %d %v", c.in, n, err)
		}
	}
	for _, c := range []struct {
		a, b int64
		want int64
		ok   bool
	}{
		{math.MinInt64, -1, 0, false},
		{-1, math.MinInt64, 0, false},
		{math.MinInt64, 1, math.MinInt64, true},
		{math.MaxInt64, 1, math.MaxInt64, true},
		{math.MaxInt64, 2, 0, false},
		{-2, 3, -6, true},
	} {
		n, ok := Multiply(c.a, c.b)
		if n != c.want || ok != c.ok {
			t.Fatalf("Multiply %d %d: %d %v", c.a, c.b, n, ok)
		}
	}
	for _, c := range []struct {
		acc, n, rate int64
		want         int64
		ok           bool
	}{
		{math.MaxInt64 - 1, 1, 1, math.MaxInt64, true},
		{math.MaxInt64, 1, 1, 0, false},
		{math.MinInt64, 0, 1, math.MinInt64, true},
		{0, -1, 1, 0, false},
		{0, math.MaxInt64, 2, 0, false},
	} {
		n, ok := MulAdd(c.acc, c.n, c.rate)
		if n != c.want || ok != c.ok {
			t.Fatalf("MulAdd %+v: %d %v", c, n, ok)
		}
	}
}
