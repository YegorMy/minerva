package extraction

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/YegorMy/minerva/model"
)

var markdownPrefix = regexp.MustCompile(`(?m)^[ \t]{0,3}(?:>+[ \t]*|[-*+][ \t]+|[0-9]+[.)][ \t]+|#{1,6}[ \t]+)`)

// quoteMode is cumulative: every level also applies the ones before it (whitespace always).
type quoteMode struct{ typography, markdown, fold bool }

type quoteText struct {
	text       string
	start, end []int // each normalized UTF-8 byte maps to the original bytes it came from
}

// resolveQuote finds quote inside one slice text and returns an exact byte range of the
// ORIGINAL text. An exact match wins and an exact ambiguity is final. Otherwise the
// normalization levels (whitespace, typography, markdown, casefold) are tried in order and
// each must match exactly once. With normalize false only the exact step runs
// (quote-resolver/1). The returned code is "" on success.
func resolveQuote(text []byte, quote string, normalize bool) (start, end int, code model.ReasonCode) {
	q := []byte(quote)
	if !utf8.Valid(q) || len(q) == 0 {
		return 0, 0, model.ReasonQuoteNotFound
	}
	if first := bytes.Index(text, q); first >= 0 {
		if bytes.Index(text[first+1:], q) >= 0 { // overlapping occurrences count
			return 0, 0, model.ReasonQuoteAmbiguous
		}
		return first, first + len(q), ""
	}
	if !normalize {
		return 0, 0, model.ReasonQuoteNotFound
	}
	src := string(text)
	for _, mode := range []quoteMode{{}, {typography: true}, {typography: true, markdown: true}, {typography: true, markdown: true, fold: true}} {
		s, n := normalizeQuote(src, mode), normalizeQuote(quote, mode)
		if n.text == "" {
			continue
		}
		at := strings.Index(s.text, n.text)
		if at < 0 {
			continue
		}
		if at != strings.LastIndex(s.text, n.text) { // overlapping matches differ here too
			return 0, 0, model.ReasonQuoteAmbiguous
		}
		start, end = s.start[at], s.end[at+len(n.text)-1]
		// A fold may expand one rune (ß -> ss): reject a match that starts or ends inside
		// such an expansion.
		if normalizeQuote(src[start:end], mode).text == n.text {
			return start, end, ""
		}
	}
	return 0, 0, model.ReasonQuoteNotFound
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
		if mode.markdown && strings.HasPrefix(text[i:], "](") { // link target: [label](url) reads as label
			if j := strings.IndexByte(text[i:], ')'); j > 0 {
				i += j + 1
				continue
			}
		}
		r, n := utf8.DecodeRuneInString(text[i:])
		start, end := i, i+n
		i = end
		if skip[start] || (mode.markdown && (r == '`' || r == '[')) {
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
		s := string(r)
		if mode.typography {
			switch r {
			case '«', '»', '“', '”', '„', '\'', '‘', '’':
				s = `"`
			case '—', '–', '−':
				s = "-"
			case '…':
				s = "..."
			}
		}
		if mode.fold {
			s = folder.String(s)
		}
		emit(s, start, end)
	}
	out.text = b.String()
	return out
}
