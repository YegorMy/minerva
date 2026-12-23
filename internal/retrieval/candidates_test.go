package retrieval

import (
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestCandidateFusionGolden(t *testing.T) {
	a := model.SpanRef{EventID: "a", Revision: 1, End: 1}
	b := model.SpanRef{EventID: "b", Revision: 1, End: 1}
	pool := map[string]*candidate{}
	if err := addCandidates(pool, []model.DocHit{{Rank: 1, Spans: []model.SpanRef{a}}, {Rank: 2, Spans: []model.SpanRef{a, b}}, {Rank: 3, Spans: []model.SpanRef{b}}}, "lexical"); err != nil {
		t.Fatal(err)
	}
	if err := addCandidates(pool, []model.DocHit{{Rank: 1, Spans: []model.SpanRef{b}}}, "vector"); err != nil {
		t.Fatal(err)
	}
	ca, cb := pool[spanKey(a)], pool[spanKey(b)]
	if len(pool) != 2 || ca.score != 0.01639344262295082 || cb.score != 0.03252247488101534 || strings.Join(ca.routes, ",") != "lexical" || strings.Join(cb.routes, ",") != "lexical,vector" {
		t.Fatalf("fusion changed: a=%+v b=%+v", ca, cb)
	}
}

func TestInvalidLateCandidateDoesNotChangePool(t *testing.T) {
	sl := model.SpanRef{EventID: "a", Revision: 1, End: 1}
	pool := map[string]*candidate{}
	err := addCandidates(pool, []model.DocHit{{Rank: 1, Spans: []model.SpanRef{sl}}, {Rank: 0, Spans: []model.SpanRef{sl}}}, "lexical")
	if !errors.Is(err, model.ErrInvalid) || len(pool) != 0 {
		t.Fatalf("invalid input partially changed pool: %+v (%v)", pool, err)
	}
}
