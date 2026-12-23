package fake

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/embed"
)

func TestFakeDeterministicNormalizedAndBounded(t *testing.T) {
	e := New()
	if err := e.Profile().Validate(); err != nil {
		t.Fatal(err)
	}
	a, usage, err := e.Embed(context.Background(), embed.KindDocument, []string{"память memory API_07", "🦉"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := e.Embed(context.Background(), embed.KindDocument, []string{"память memory API_07", "🦉"})
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatal("not deterministic")
	}
	if usage.Calls == nil || *usage.Calls != 1 || usage.InputTokens == nil {
		t.Fatal("missing measured usage")
	}
	for _, v := range a {
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if math.Abs(norm-1) > 1e-5 {
			t.Fatal("not unit norm")
		}
	}
	if _, _, err := e.Embed(context.Background(), embed.KindQuery, []string{strings.Repeat("x", 8193)}); err == nil {
		t.Fatal("overlong silently truncated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := e.Embed(ctx, embed.KindQuery, []string{"x"}); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
}
