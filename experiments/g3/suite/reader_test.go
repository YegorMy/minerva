package suite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/suite"
)

var convs = []string{"conv_a", "conv_b"}

func open(fx g3fx.Suite, split string, sha ident.SHA256) (*suite.Loaded, error) {
	return suite.Open(context.Background(), fx.Root, split, sha)
}

func TestG01OpenSelectsAFixedVersionAndPins(t *testing.T) {
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convs})
	l, err := open(fx, "cal", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(l.Questions()); got != 6 || l.Pin.Denominator != 6 || l.Pin.Split != "cal" || l.Pin.DataFreezeSHA != fx.FreezeSHA || l.Pin.ScopeSHA != fx.ScopeSHA {
		t.Fatalf("pin %+v questions %d", l.Pin, got)
	}
	if !l.Pin.SuiteSHA.Valid() || !l.Pin.ChainSHA.Valid() {
		t.Fatalf("pin hashes %+v", l.Pin)
	}
	sc := l.SourceScope()
	if sc.ScopeSHA != fx.ScopeSHA || sc.Split != "cal" || strings.Join(sc.Conversations, ",") != "conv_a,conv_b" {
		t.Fatalf("scope %+v", sc)
	}
	// the A-fixed version is the one selected, never the original
	var fixed suite.Gold
	for _, it := range l.Items() {
		if strings.HasPrefix(it.CaseID, "c-03") {
			g, ok := l.Gold(l.Mapping().OpaqueOf[it.QID])
			if !ok {
				t.Fatal("no gold for fixed item")
			}
			fixed = g
		}
	}
	if len(fixed.Required) != 1 || !strings.HasPrefix(fixed.Required[0], "fixed ") {
		t.Fatalf("original version selected: %v", fixed.Required)
	}
	// queries are exactly the candidate queries; supports resolve to spans
	seen := map[string]bool{}
	for _, q := range l.Questions() {
		seen[q.Query] = true
	}
	for _, q := range fx.Queries {
		if !seen[q] {
			t.Fatalf("query %q missing", q)
		}
	}
	for _, it := range l.Items() {
		g, _ := l.Gold(l.Mapping().OpaqueOf[it.QID])
		if len(g.SupportGroups) != 1 || g.SupportGroups[0][0].Ref.EventID != "evt_x" || g.SupportGroups[0][0].PartSHA256 == "" {
			t.Fatalf("support groups %+v", g.SupportGroups)
		}
	}
}

func rewriteLine(i int, f func(map[string]any)) func([][]byte) [][]byte {
	return func(lines [][]byte) [][]byte {
		var m map[string]any
		_ = json.Unmarshal(lines[i], &m)
		f(m)
		b, _ := json.Marshal(m)
		lines[i] = b
		return lines
	}
}

func TestG01RefusesEveryMismatchBeforeUse(t *testing.T) {
	flip := func(b []byte) []byte { return bytes.Replace(b, []byte("Какой"), []byte("Каков"), 1) }
	flip2 := func(b []byte) []byte { return bytes.Replace(b, []byte("Какой"), []byte("Каков"), 1) }
	cases := []struct {
		name string
		o    g3fx.SuiteOpts
		sha  func(g3fx.Suite) ident.SHA256
		spl  string
		want ident.Code
	}{
		{"wrong freeze sha", g3fx.SuiteOpts{}, func(fx g3fx.Suite) ident.SHA256 { return ident.HashBytes([]byte("x")) }, "cal", ident.CodeHashMismatch},
		{"other split", g3fx.SuiteOpts{}, nil, "eval", ident.CodeSplitMismatch},
		{"candidate line changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/attempts/G-1/candidates.jsonl": flip}}, nil, "cal", ident.CodeHashMismatch},
		{"verdict line changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/attempts/V-1/verdicts.jsonl": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"explanation":""`), []byte(`"explanation":" "`), 1)
		}}}, nil, "cal", ident.CodeHashMismatch},
		{"suite file changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/attempts/C-fin/suite.jsonl": func(b []byte) []byte { return append(b, '\n') }}}, nil, "cal", ident.CodeHashMismatch},
		{"chain disagrees with suite", g3fx.SuiteOpts{EditFreeze: func(m map[string]any) {
			c := m["splits"].(map[string]any)["cal"].(map[string]any)["chain"].([]any)[0].(map[string]any)
			c["fixed_line_sha256"] = string(ident.HashBytes([]byte("other")))
		}}, nil, "cal", ident.CodeHashMismatch},
		{"duplicate qid", g3fx.SuiteOpts{EditSuite: rewriteLine(1, func(m map[string]any) { m["qid"] = "cal-Q-001" })}, nil, "cal", ident.CodeDuplicateID},
		{"duplicate case id", g3fx.SuiteOpts{EditSuite: rewriteLine(1, func(m map[string]any) {
			m["case_id"] = "c-05-" + g3fx.SentinelCase
		})}, nil, "cal", ident.CodeDuplicateID},
		{"duplicate json key", g3fx.SuiteOpts{EditSuite: func(l [][]byte) [][]byte {
			l[0] = []byte(`{"schema":"g3-suite-item/1","qid":"a","qid":"b"}`)
			return l
		}}, nil, "cal", ident.CodeStrictJSON},
		{"path escape", g3fx.SuiteOpts{EditFreeze: func(m map[string]any) {
			m["splits"].(map[string]any)["cal"].(map[string]any)["final_c"].(map[string]any)["attempt_id"] = "../C-fin"
		}}, nil, "cal", ident.CodePathEscape},
		{"oversize suite", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/attempts/C-fin/suite.jsonl": func(b []byte) []byte {
			return append(b, bytes.Repeat([]byte(" "), 3<<20)...)
		}}}, nil, "cal", ident.CodeOversize},
		{"denominator", g3fx.SuiteOpts{EditFreeze: func(m map[string]any) {
			m["splits"].(map[string]any)["cal"].(map[string]any)["kept"].(map[string]any)["total"] = 7
		}}, nil, "cal", ident.CodeDenominator},
		{"scope file changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/packs-v2/cal-scope.json": func(b []byte) []byte { return append(b, ' ') }}}, nil, "cal", ident.CodeScopeMismatch},
		{"source md changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/packs-v2/p1/source.md": func(b []byte) []byte { return append(b, ' ') }}}, nil, "cal", ident.CodeScopeMismatch},
		{"fixed candidate line changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/vars/V-cal-rever-candidates.jsonl": flip2}}, nil, "cal", ident.CodeHashMismatch},
		{"alias map changed", g3fx.SuiteOpts{Tamper: map[string]func([]byte) []byte{"private/packs-v2/p1/alias-map.json": func(b []byte) []byte { return append(b, ' ') }}}, nil, "cal", ident.CodeScopeMismatch},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.o.Conversations = convs
			fx := g3fx.WriteSuite(t, c.o)
			sha := fx.FreezeSHA
			if c.sha != nil {
				sha = c.sha(fx)
			}
			l, err := open(fx, c.spl, sha)
			if err == nil || l != nil {
				t.Fatalf("accepted: %v", err)
			}
			if got := ident.CodeOf(err); got != c.want {
				t.Fatalf("code %q want %q (%v)", got, c.want, err)
			}
			for _, leak := range []string{"Какой", "Что", g3fx.SentinelGold, g3fx.SentinelCase, "advice", "владельц"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error leaks %q: %v", leak, err)
				}
			}
		})
	}
}
