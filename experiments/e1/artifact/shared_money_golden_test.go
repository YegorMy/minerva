package artifact_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/pricetable"
)

func TestNativeAndArtifactDecimalContracts(t *testing.T) {
	for _, c := range []struct {
		in               string
		up               bool
		native, artifact string
	}{
		{"0", false, "0", "0"},
		{"0.50", false, "500000000000", "500000000000"},
		{"999999.999999999999", false, "999999999999999999", "999999999999999999"},
		{"1000000", false, "1000000000000000000", "e1 artifact: invalid format: bad USD amount"},
		{"1.0000000000000", false, "1000000000000", "e1 artifact: invalid format: bad USD amount"},
		{"0.0000000000011", true, "2", "e1 artifact: invalid format: bad USD amount"},
		{"0.0000000000011", false, "price table: more than 12 fractional digits: invalid input", "e1 artifact: invalid format: bad USD amount"},
		{"9223372.036854775807", false, "9223372036854775807", "e1 artifact: invalid format: bad USD amount"},
		{"9223372.036854775808", false, "price table: amount too large: invalid input", "e1 artifact: invalid format: bad USD amount"},
		{"9223372.0368547758071", true, "price table: amount too large: invalid input", "e1 artifact: invalid format: bad USD amount"},
		{"01", false, "price table: not a plain decimal amount: invalid input", "e1 artifact: invalid format: bad USD amount"},
		{"1e3", false, "price table: not a plain decimal amount: invalid input", "e1 artifact: invalid format: bad USD amount"},
	} {
		t.Run(fmt.Sprintf("%s/up=%v", c.in, c.up), func(t *testing.T) {
			n, err := pricetable.DecimalUSDToPico(c.in, c.up)
			if got := amountResult(n, err); got != c.native || (err != nil && !errors.Is(err, model.ErrInvalid)) {
				t.Fatalf("native %q %v", got, err)
			}
			a, err := artifact.ParseMoney(c.in)
			if got := amountResult(int64(a), err); got != c.artifact || (err != nil && !errors.Is(err, artifact.ErrFormat)) {
				t.Fatalf("artifact %q %v", got, err)
			}
		})
	}
}

func amountResult(n int64, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprint(n)
}

func TestArtifactRateAndSignedArithmeticContracts(t *testing.T) {
	for _, c := range []struct {
		raw, canonical string
		tokens         int64
		cost           string
	}{
		{"0.100000", "0.1", 3, "300000"},
		{"0.000001", "0.000001", 1, "1"},
		{"999999.999999", "999999.999999", 1, "999999999999"},
		{"2", "2", -1, "e1 artifact: invalid format: negative tokens"},
		{"2", "2", math.MaxInt64, "e1 artifact: invalid format: money overflow"},
	} {
		var r artifact.Rate
		if err := json.Unmarshal([]byte(c.raw), &r); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(r)
		if err != nil || string(b) != c.canonical {
			t.Fatalf("rate %s: %s %v", c.raw, b, err)
		}
		n, err := r.Cost(c.tokens)
		if got := amountResult(int64(n), err); got != c.cost {
			t.Fatalf("cost %s: %q", c.raw, got)
		}
	}
	for _, raw := range []string{"1e2", "0.0000001", "1000000", "-1"} {
		var r artifact.Rate
		if err := json.Unmarshal([]byte(raw), &r); !errors.Is(err, artifact.ErrFormat) || err.Error() != "e1 artifact: invalid format: bad price" {
			t.Fatalf("bad rate %s: %v", raw, err)
		}
	}
	for _, c := range []struct {
		a, b int64
		want string
	}{
		{math.MaxInt64, 1, "e1 artifact: invalid format: money overflow"},
		{math.MinInt64, -1, "e1 artifact: invalid format: money overflow"},
		{math.MaxInt64, math.MinInt64, "-1"},
	} {
		n, err := artifact.Money(c.a).Add(artifact.Money(c.b))
		if got := amountResult(int64(n), err); got != c.want {
			t.Fatalf("add %d %d: %q", c.a, c.b, got)
		}
	}
	// Signed Rate construction is public; keep its current exact multiplication.
	n, err := artifact.Rate(-2).Cost(3)
	if err != nil || n != -6 {
		t.Fatalf("signed rate %d %v", n, err)
	}
}
