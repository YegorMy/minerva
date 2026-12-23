package judge_test

import (
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/judge"
)

func TestG11ParseVerdictIsStrict(t *testing.T) {
	ok := map[string]string{
		`{"explanation":"meets all","verdict":"yes"}`:      "yes",
		`{"verdict":"no","explanation":"misses claim"}`:    "no",
		"{\"explanation\":\"x\",\"verdict\":\"  YES\\n\"}": "yes",
		`{"explanation":"x","verdict":"No"}`:               "no",
		" {\"explanation\":\"x\",\"verdict\":\"yes\"}\n":   "yes",
		`{"explanation":"","verdict":"yEs"}`:               "yes",
	}
	for raw, want := range ok {
		v, _, err := judge.Parse([]byte(raw))
		if err != nil || v != want {
			t.Errorf("%q: %q %v", raw, v, err)
		}
	}
	bad := map[string]string{
		"duplicate verdict": `{"explanation":"x","verdict":"yes","verdict":"no"}`,
		"duplicate explain": `{"explanation":"x","explanation":"y","verdict":"yes"}`,
		"trailing object":   `{"explanation":"x","verdict":"yes"} {"explanation":"x","verdict":"no"}`,
		"trailing text":     `{"explanation":"x","verdict":"yes"} yes`,
		"prose before":      `Verdict: yes {"explanation":"x","verdict":"yes"}`,
		"free text":         `The answer is correct, verdict yes.`,
		"fenced":            "```json\n{\"explanation\":\"x\",\"verdict\":\"yes\"}\n```",
		"verdict number":    `{"explanation":"x","verdict":1}`,
		"verdict bool":      `{"explanation":"x","verdict":true}`,
		"verdict null":      `{"explanation":"x","verdict":null}`,
		"verdict missing":   `{"explanation":"says yes"}`,
		"off protocol":      `{"explanation":"x","verdict":"maybe"}`,
		"yes with period":   `{"explanation":"x","verdict":"yes."}`,
		"yes yes":           `{"explanation":"x","verdict":"yes yes"}`,
		"unicode lookalike": "{\"explanation\":\"x\",\"verdict\":\"yеs\"}",
		"fullwidth":         "{\"explanation\":\"x\",\"verdict\":\"ｙｅｓ\"}",
		"extra key":         `{"explanation":"x","verdict":"yes","confidence":1}`,
		"array":             `[{"explanation":"x","verdict":"yes"}]`,
		"empty":             ``,
		"truncated":         `{"explanation":"x","verdict":"ye`,
		"nbsp padded":       "{\"explanation\":\"x\",\"verdict\":\" yes\"}",
		"invalid utf8":      "{\"explanation\":\"\xff\",\"verdict\":\"yes\"}",
	}
	for name, raw := range bad {
		v, _, err := judge.Parse([]byte(raw))
		if err == nil || v != "" {
			t.Errorf("%s: parsed as %q", name, v)
		}
	}
}

func TestG11ExplanationDefectDoesNotUnparseAVerdict(t *testing.T) {
	cases := map[string]struct{ raw, defect string }{
		"missing":    {`{"verdict":"yes"}`, "missing"},
		"not string": {`{"explanation":42,"verdict":"no"}`, "not_string"},
		"too long":   {`{"explanation":"` + strings.Repeat("я", judge.MaxExplanationRune+50) + `","verdict":"yes"}`, "too_long"},
		"clean":      {`{"explanation":"fine","verdict":"yes"}`, ""},
	}
	for name, c := range cases {
		p, err := judge.ParseFull([]byte(c.raw))
		if err != nil || p.ExplanationDefect != c.defect || (p.Verdict != "yes" && p.Verdict != "no") {
			t.Errorf("%s: %+v %v", name, p, err)
		}
		if name == "too long" && len([]rune(p.Explanation)) > judge.MaxExplanationRune {
			t.Errorf("explanation kept in full: %d runes", len([]rune(p.Explanation)))
		}
	}
	if _, err := judge.ParseFull([]byte(strings.Repeat("x", judge.MaxOutputBytes+1))); err == nil {
		t.Error("oversize output parsed")
	}
}

func TestG11ParseErrorNeverCarriesOutputText(t *testing.T) {
	_, _, err := judge.Parse([]byte(`secret-gold-text {"verdict":"yes"}`))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
}
