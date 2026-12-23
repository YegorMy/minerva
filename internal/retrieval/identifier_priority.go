package retrieval

import (
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"golang.org/x/text/unicode/norm"
)

const identifierCandidateLimit = 20

// projectionWords preserves original capitalization for the pinned identifier
// classifier. Normalize and identifier priority must split the same source bytes.
func projectionWords(text string) []string {
	return strings.FieldsFunc(norm.NFC.String(text), func(r rune) bool { return !wordRune(r) })
}

// identifierTerms returns a conjunction of distinct pinned identifier tokens,
// not exact whole-compound identity: INV-2024-0173 contributes 2024 and 0173.
func identifierTerms(text string) []string {
	seen := map[string]bool{}
	for _, word := range projectionWords(text) {
		word = strings.Trim(word, "'")
		if word != "" && identifier(word) {
			seen["ident"+hex.EncodeToString([]byte(strings.ToLower(word)))] = true
		}
	}
	out := make([]string, 0, len(seen))
	for word := range seen {
		out = append(out, word)
	}
	sort.Strings(out)
	return out
}

func containsAllIdentifiers(text string, want []string) bool {
	got := map[string]bool{}
	for _, id := range identifierTerms(text) {
		got[id] = true
	}
	for _, id := range want {
		if !got[id] {
			return false
		}
	}
	return len(want) > 0
}

// identifierPriority does at most one authorized OpenSpan per lexical candidate.
// It verifies ALL terms in that exact span before selecting one contribution.
func (e *Engine) identifierPriority(ctx context.Context, auth model.Auth, want []string, hits []model.DocHit, dense map[string]*candidate, maxBytes int) (*candidate, error) {
	if len(hits) > identifierCandidateLimit {
		return nil, model.ErrInvalid
	}
	for _, h := range hits {
		if h.Rank <= 0 || len(h.Spans) != 1 || h.Spans[0].ValidateShape() != nil || h.Spans[0].End-h.Spans[0].Start > maxBytes {
			return nil, model.ErrInvalid
		}
	}
	var best *candidate
	bestLexicalRank := 0
	seen := map[string]bool{}
	for _, h := range hits {
		span := h.Spans[0]
		key := spanKey(span)
		if seen[key] {
			continue
		}
		seen[key] = true
		quote, err := e.reader.OpenSpan(ctx, auth, span)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, model.ErrDenied) || errors.Is(err, model.ErrDeleted) || errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if spanKey(quote.Ref) != key || len(quote.Text) != span.End-span.Start || !utf8.ValidString(quote.Text) {
			return nil, model.ErrInvalid
		}
		if !containsAllIdentifiers(quote.Text, want) {
			continue
		}
		c := candidate{span: span, key: key}
		if d := dense[key]; d != nil {
			c.score = d.score // Monotonic vector-rank score; no lexical vote added.
		}
		better := best == nil || c.score > best.score
		if best != nil && c.score == best.score {
			if c.score == 0 && h.Rank != bestLexicalRank {
				better = h.Rank < bestLexicalRank
			} else {
				better = c.key < best.key
			}
		}
		if better {
			best, bestLexicalRank = &c, h.Rank
		}
	}
	return best, nil
}
