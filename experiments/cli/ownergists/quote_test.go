package ownergists

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestQuoteResolverOriginalByteSpans(t *testing.T) {
	for _, tc := range []struct{ text, quote, span, code string }{
		{"prefix **Красный** дом\n > `Blue`\n", "Красный дом Blue", "Красный** дом\n > `Blue", ""},
		{"начало: 🍉\tзелёный\n  дом.", "🍉 зелёный дом.", "🍉\tзелёный\n  дом.", ""},
		{"«КРАСНЫЙ» — дом", `"красный" - дом`, "«КРАСНЫЙ» — дом", ""},
		{"Straße", "STRASSE", "Straße", ""},
		{"**red** and RED", "RED", "RED", ""},
		{"1. **Alpha**\n2. Beta", "Alpha Beta", "Alpha**\n2. Beta", ""},
		{"red red", "red", "", "gist_quote_ambiguous"},
		{"**red** and red", "RED", "", "gist_quote_ambiguous"},
		{"aaaa", "AAA", "", "gist_quote_ambiguous"},
		{"red wall", "blue wall", "", "gist_quote_not_found"},
		{"ßx", "sx", "", "gist_quote_not_found"},
		{"red", "", "", "gist_quote_empty"},
	} {
		t.Run(tc.quote, func(t *testing.T) {
			start, end, code := resolveQuote(tc.text, tc.quote)
			if code != tc.code {
				t.Fatalf("code=%s want=%s", code, tc.code)
			}
			if code != "" {
				return
			}
			if start < 0 || end > len(tc.text) || start >= end || !utf8.ValidString(tc.text[start:end]) || tc.text[start:end] != tc.span {
				t.Fatalf("wrong original byte span %d:%d", start, end)
			}
			if !strings.Contains(tc.text, tc.span) {
				t.Fatal("invented source text")
			}
		})
	}
}
