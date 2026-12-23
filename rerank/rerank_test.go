package rerank

import (
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestValidateScores(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	for name, c := range map[string]struct {
		n  int
		s  []float64
		ok bool
	}{
		"ok": {2, []float64{1, -2}, true}, "empty": {0, nil, true},
		"short": {2, []float64{1}, false}, "long": {1, []float64{1, 2}, false},
		"nan": {1, []float64{nan}, false}, "+inf": {1, []float64{inf}, false}, "-inf": {1, []float64{-inf}, false},
	} {
		err := ValidateScores(c.n, c.s)
		if c.ok && err != nil || !c.ok && !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOrder(t *testing.T) {
	got, err := Order([]float64{0.5, 0.9, 0.5, 0.1}, []string{"b", "z", "a", "c"})
	if err != nil || !reflect.DeepEqual(got, []int{1, 2, 0, 3}) {
		t.Fatalf("got %v %v", got, err)
	}
	if got, err := Order(nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	if _, err := Order([]float64{1, 2}, []string{"a", "a"}); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("duplicate keys: %v", err)
	}
	if _, err := Order([]float64{1, 2}, []string{"a"}); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("length mismatch: %v", err)
	}
	if _, err := Order([]float64{math.NaN()}, []string{"a"}); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("nan: %v", err)
	}
}
