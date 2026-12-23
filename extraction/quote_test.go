package extraction

import (
	"testing"

	"github.com/YegorMy/minerva/model"
)

// All texts are synthetic.
func TestResolveQuote(t *testing.T) {
	for _, tc := range []struct {
		name, text, quote, span string
		code                    model.ReasonCode
	}{
		{"exact first", "red RED red-ish", "RED", "RED", ""},
		{"whitespace", "начало: 🍉\tзелёный\n  дом.", "🍉 зелёный дом.", "🍉\tзелёный\n  дом.", ""},
		{"typography quotes dash", "«Красный» — дом", `"Красный" - дом`, "«Красный» — дом", ""},
		{"typography ellipsis", "wait… then go", "wait... then go", "wait… then go", ""},
		{"typography curly", "she said “hi” now", `she said "hi" now`, "she said “hi” now", ""},
		{"markdown bold and code", "prefix **Красный** дом\n > `Blue`\n", "Красный дом Blue", "Красный** дом\n > `Blue", ""},
		{"markdown list", "1. **Alpha**\n2. Beta", "Alpha Beta", "Alpha**\n2. Beta", ""},
		{"markdown link", "see [the docs](https://x.test/a) now", "see the docs now", "see [the docs](https://x.test/a) now", ""},
		{"casefold cyrillic", "ПРИВЕТ, Мир", "привет, мир", "ПРИВЕТ, Мир", ""},
		{"fold sharp s full", "Straße", "STRASSE", "Straße", ""},
		{"fold partial expansion rejected", "ßx", "sx", "", model.ReasonQuoteNotFound},
		{"emoji offsets", "🍉🍉 и **ёж** 🍉", "и ёж", "и **ёж", ""},
		{"normalized ambiguity", "**red** and red", "RED", "", model.ReasonQuoteAmbiguous},
		{"normalized overlapping ambiguity", "aaaa", "AAA", "", model.ReasonQuoteAmbiguous},
		{"exact ambiguity not rescued", "red red RED", "red", "", model.ReasonQuoteAmbiguous},
		{"not found", "red wall", "blue wall", "", model.ReasonQuoteNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, code := resolveQuote([]byte(tc.text), tc.quote, true)
			if code != tc.code {
				t.Fatalf("code=%q want=%q", code, tc.code)
			}
			if code == "" && tc.text[start:end] != tc.span {
				t.Fatalf("span %q want %q", tc.text[start:end], tc.span)
			}
		})
	}
}

func TestResolveQuoteExactVersionDoesNotNormalize(t *testing.T) {
	if _, _, code := resolveQuote([]byte("«Красный» дом"), `"Красный" дом`, false); code != model.ReasonQuoteNotFound {
		t.Fatalf("quote-resolver/1 must stay exact-only, got %q", code)
	}
	if s, e, code := resolveQuote([]byte("a b"), "b", false); code != "" || s != 2 || e != 3 {
		t.Fatal("exact still works")
	}
}

func TestResolveEvidenceStoresOriginalSource(t *testing.T) {
	text := "He lives in **Berlin**, “Germany”."
	w := model.WindowRef{Slices: []model.WindowSlice{{Alias: "a", EventID: "e1", EventRevision: 1, Start: 10, End: 10 + len(text)}}}
	read := func(model.WindowSlice) ([]byte, error) { return []byte(text), nil }
	ev := []ItemEvidence{{"a", `lives in Berlin, "Germany".`}}
	r, err := ResolveEvidence(w, ev, read, model.ResolverVersion)
	if err != nil || r.Cause != "" || len(r.Refs) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	sp := r.Refs[0].Span
	if got := text[sp.Start-10 : sp.End-10]; got != "lives in **Berlin**, “Germany”." {
		t.Fatalf("span covers %q", got)
	}
	if r, _ := ResolveEvidence(w, ev, read, model.ResolverExactVersion); r.Cause != model.ReasonQuoteNotFound {
		t.Fatalf("old version: %q", r.Cause)
	}
}
