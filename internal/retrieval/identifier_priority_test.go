package retrieval

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestIdentifierTermsMatchPinnedProjectionAndCompoundLimits(t *testing.T) {
	p, err := NewProjector(DefaultProjection())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"ordinary Russian память", nil},
		{"500 g in 2024 at 3", []string{"500", "2024", "3"}},
		{"INV-2024-0173", []string{"2024", "0173"}},
		{"v1.4.2", []string{"v1", "4", "2"}},
		{"API_7 api_7 CacheKey Dеvice", []string{"api_7", "cachekey", "dеvice"}},
	} {
		got := identifierTerms(tc.query)
		var words []string
		projection, err := p.Normalize(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		for _, term := range got {
			b, err := hex.DecodeString(strings.TrimPrefix(term, "ident"))
			if err != nil || !slices.Contains(strings.Fields(projection), term) {
				t.Fatal("priority tokenizer diverged from projection")
			}
			words = append(words, string(b))
		}
		sort.Strings(words)
		sort.Strings(tc.want)
		if !reflect.DeepEqual(words, tc.want) {
			t.Fatalf("%q: %v != %v", tc.query, words, tc.want)
		}
	}
	for _, tc := range []struct {
		query, text string
		match       bool
	}{
		{"INV-2024-0173", "invoice INV-2024-0173 approved", true},
		{"INV-2024-0173", "invoice INV-2024-0174 approved", false},
		{"INV-2024-0173", "other prefix XYZ-2024-0173", true},
		{"INV-2024-0173", "year 2024 and unrelated number 0173", true},
		{"v1.4.2", "release v1.4.2", true},
		{"v1.4.2", "release v1.4.3", false},
		{"API_7 USER_8 API_7", "API_7 alone", false},
	} {
		if containsAllIdentifiers(tc.text, identifierTerms(tc.query)) != tc.match {
			t.Fatalf("wrong token conjunction for %q in %q", tc.query, tc.text)
		}
	}
}

type priorityReader struct {
	EvidenceReader
	texts map[string]string
	deny  string
	calls int
}

func (r *priorityReader) OpenSpan(_ context.Context, _ model.Auth, span model.SpanRef) (model.SpanQuote, error) {
	r.calls++
	if span.EventID == r.deny {
		return model.SpanQuote{}, model.ErrDenied
	}
	return model.SpanQuote{Ref: span, Text: r.texts[span.EventID]}, nil
}

func TestIdentifierPriorityVerifiesAllAndUsesDenseRankWithinBound(t *testing.T) {
	r := &priorityReader{texts: map[string]string{"best": "API_7 USER_8", "weak": "API_7 USER_8", "partial": "API_7"}}
	e := &Engine{reader: r}
	hit := func(id string, rank int) model.DocHit {
		return model.DocHit{Rank: rank, Spans: []model.SpanRef{{EventID: id, Revision: 1, End: len(r.texts[id])}}}
	}
	hits := []model.DocHit{hit("partial", 1), hit("weak", 2), hit("best", 3)}
	pool := map[string]*candidate{}
	for i, score := range []float64{1, 0.1, 0.5} {
		key := spanKey(hits[i].Spans[0])
		pool[key] = &candidate{score: score}
	}
	want := identifierTerms("API_7 USER_8")
	best, err := e.identifierPriority(context.Background(), model.Auth{}, want, hits, pool, 1024)
	if err != nil || best == nil || best.span.EventID != "best" || r.calls != 3 {
		t.Fatal("failed conjunction or dense priority", best, err, r.calls)
	}
	r.deny, r.calls = "best", 0
	best, err = e.identifierPriority(context.Background(), model.Auth{}, want, hits, pool, 1024)
	if err != nil || best == nil || best.span.EventID != "weak" {
		t.Fatal("denied proof used", best, err)
	}
	r.calls = 0
	tooMany := make([]model.DocHit, identifierCandidateLimit+1)
	if _, err := e.identifierPriority(context.Background(), model.Auth{}, want, tooMany, pool, 1024); !errors.Is(err, model.ErrInvalid) || r.calls != 0 {
		t.Fatal("oversized candidate page opened source bytes")
	}
}
