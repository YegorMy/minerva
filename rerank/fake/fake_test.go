package fake

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

var _ rerank.Reranker = (*Reranker)(nil)

func TestProfile(t *testing.T) {
	p := New().Profile()
	if p.Provider != "fake" || p.Validate() != nil || p.ID != model.RerankerProfileID(p) {
		t.Fatalf("bad profile %+v", p)
	}
}

func TestDeterministic(t *testing.T) {
	docs := []string{"The cat sat", "dog", "cat and dog", ""}
	a, u, err := New().Rerank(context.Background(), "cat dog", docs)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _ := New().Rerank(context.Background(), "cat dog", docs)
	if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(a, []float64{0.5, 0.5, 1, 0}) {
		t.Fatalf("got %v %v", a, b)
	}
	if rerank.ValidateScores(len(docs), a) != nil || u.Calls == nil || *u.Calls != 1 {
		t.Fatalf("usage %+v", u)
	}
	s, _, err := New().Rerank(context.Background(), "", nil)
	if err != nil || len(s) != 0 {
		t.Fatalf("empty: %v %v", s, err)
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := New().Rerank(ctx, "q", []string{"d"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestOversize(t *testing.T) {
	_, _, err := New().Rerank(context.Background(), "q", []string{"ok", strings.Repeat("x", MaxPairBytes)})
	if !errors.Is(err, ErrOversizedPair) || !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
	if _, _, err := New().Rerank(context.Background(), "q", []string{"\xff"}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("invalid utf8: %v", err)
	}
}
