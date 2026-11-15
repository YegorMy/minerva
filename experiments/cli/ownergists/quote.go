package ownergists

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

const quoteResolverVersion = "gist-quote/2"

var markdownPrefix = regexp.MustCompile(`(?m)^[ \t]{0,3}(?:>+[ \t]*|[-*+][ \t]+|[0-9]+[.)][ \t]+|#{1,6}[ \t]+)`)

type quoteMode struct{ typography, markdown, fold bool }
type quoteText struct {
	text       string
	start, end []int // each normalized UTF-8 byte maps to original source bytes
}

// resolveQuote always returns a contiguous, exact range in the original text.
// Exact matches win; ambiguity never falls through to a broader normalization.
func resolveQuote(text, quote string) (int, int, string) {
	if quote == "" {
		return 0, 0, "gist_quote_empty"
	}
	if at := strings.Index(text, quote); at >= 0 {
		if at != strings.LastIndex(text, quote) {
			return 0, 0, "gist_quote_ambiguous"
		}
		return at, at + len(quote), ""
	}
	for _, mode := range []quoteMode{{}, {typography: true}, {typography: true, markdown: true}, {typography: true, markdown: true, fold: true}} {
		s, q := normalizeQuote(text, mode), normalizeQuote(quote, mode)
		if q.text == "" {
			continue
		}
		at := strings.Index(s.text, q.text)
		if at < 0 {
			continue
		}
		if at != strings.LastIndex(s.text, q.text) {
			return 0, 0, "gist_quote_ambiguous"
		}
		start, end := s.start[at], s.end[at+len(q.text)-1]
		// A Unicode fold may expand one rune (ß -> ss). Do not accept a match
		// starting/ending inside that expansion or with a different local context.
		if normalizeQuote(text[start:end], mode).text == q.text {
			return start, end, ""
		}
	}
	return 0, 0, "gist_quote_not_found"
}

func normalizeQuote(text string, mode quoteMode) quoteText {
	skip := make([]bool, len(text))
	if mode.markdown {
		for _, r := range markdownPrefix.FindAllStringIndex(text, -1) {
			for i := r[0]; i < r[1]; i++ {
				skip[i] = true
			}
		}
	}
	var out quoteText
	var b strings.Builder
	spaceStart, spaceEnd := -1, 0
	folder := cases.Fold()
	emit := func(s string, start, end int) {
		b.WriteString(s)
		for range len(s) {
			out.start = append(out.start, start)
			out.end = append(out.end, end)
		}
	}
	for i := 0; i < len(text); {
		if mode.markdown && (strings.HasPrefix(text[i:], "**") || strings.HasPrefix(text[i:], "__")) {
			i += 2
			continue
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		start, end := i, i+n
		i = end
		if skip[start] || (mode.markdown && r == '`') {
			continue
		}
		if unicode.IsSpace(r) {
			if spaceStart < 0 {
				spaceStart = start
			}
			spaceEnd = end
			continue
		}
		if spaceStart >= 0 && b.Len() > 0 {
			emit(" ", spaceStart, spaceEnd)
		}
		spaceStart = -1
		if mode.typography {
			switch r {
			case '«', '»', '“', '”', '„', '\'', '‘', '’':
				r = '"'
			case '—', '–', '−':
				r = '-'
			}
		}
		s := string(r)
		if mode.fold {
			s = folder.String(s)
		}
		emit(s, start, end)
	}
	out.text = b.String()
	return out
}
