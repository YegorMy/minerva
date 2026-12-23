package suite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/suite"
)

// Sealed arbiter accept (RFC-014 M093/M094): an original candidate whose verifier verdict is
// needs_review is kept when the selected, sealed A attempt decided accept for exactly that
// case and candidate. Fixtures only.

const (
	caseNR = "c-01" // the needs_review original
	suf    = "-" + g3fx.SentinelCase
)

func nrItems(mod func(items []g3fx.Item)) []g3fx.Item {
	items := g3fx.DefaultItems()
	for i := range items {
		if items[i].Case == caseNR {
			items[i].VerdictOutcome = "needs_review"
		}
	}
	if mod != nil {
		mod(items)
	}
	return items
}

func accept(c string) g3fx.ArbDecision { return g3fx.ArbDecision{Case: c, Outcome: "accept"} }

// arbFx builds an eval suite with c-01 needs_review and an A attempt accepting it; mod edits the options.
func arbFx(t *testing.T, mod func(*g3fx.SuiteOpts)) g3fx.Suite {
	t.Helper()
	o := g3fx.SuiteOpts{Split: "eval", Conversations: convs, Items: nrItems(nil),
		Arbiter: &g3fx.ArbiterOpts{Decisions: []g3fx.ArbDecision{accept(caseNR)}}}
	if mod != nil {
		mod(&o)
	}
	return g3fx.WriteSuite(t, o)
}

func spl(m map[string]any) map[string]any {
	return m["splits"].(map[string]any)["eval"].(map[string]any)
}

func attempt0(m map[string]any) map[string]any {
	return spl(m)["attempts"].(map[string]any)["list"].([]any)[0].(map[string]any)
}

func TestArbiterAcceptKeepsOriginalNeedsReviewCandidate(t *testing.T) {
	fx := arbFx(t, nil)
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if l.ArbiterAccepts() != 1 || len(l.Questions()) != 6 || l.Pin.Denominator != 6 {
		t.Fatalf("accepts %d questions %d pin %+v", l.ArbiterAccepts(), len(l.Questions()), l.Pin)
	}
	// payload and gold stay the original's
	for _, it := range l.Items() {
		if strings.HasPrefix(it.CaseID, caseNR) {
			g, ok := l.Gold(l.Mapping().OpaqueOf[it.QID])
			if !ok || len(g.Required) != 1 || !strings.HasPrefix(g.Required[0], g3fx.SentinelGold) || len(g.SupportGroups) != 1 {
				t.Fatalf("gold rewritten: %+v", g)
			}
		}
	}
}

func TestArbiterAcceptAlsoCountsForAnAlreadyAcceptedVerdict(t *testing.T) {
	fx := arbFx(t, func(o *g3fx.SuiteOpts) {
		o.Items = nil
		o.Arbiter.Decisions = []g3fx.ArbDecision{accept("c-02")}
	})
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil || l.ArbiterAccepts() != 1 {
		t.Fatalf("%v", err)
	}
}

func TestArbiterOtherOutcomesGrantNothingButMayCoexist(t *testing.T) {
	// a second case excluded by the arbiter is not an accept: pinned accept stays 1
	fx := arbFx(t, func(o *g3fx.SuiteOpts) {
		o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), {Case: "c-02", Outcome: "exclude"}, {Case: "c-04", Outcome: "accept_fixed"}}
	})
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil || l.ArbiterAccepts() != 1 {
		t.Fatalf("%v", err)
	}
}

func TestArbiterAcceptRefusals(t *testing.T) {
	zeroSHA := string(ident.HashBytes([]byte("other")))
	edit := func(f func(m map[string]any)) func(*g3fx.SuiteOpts) {
		return func(o *g3fx.SuiteOpts) { o.EditFreeze = f }
	}
	cases := []struct {
		name string
		mod  func(*g3fx.SuiteOpts)
		want ident.Code // "" = any refusal
	}{
		{"wrong case", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "accept", CaseID: "c-99" + suf}}
		}, ident.CodeHashMismatch},
		{"wrong candidate sha", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "accept", CandidateSHA: zeroSHA}}
		}, ident.CodeHashMismatch},
		{"outcome exclude with a pinned accept", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "exclude"}}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 1} }
		}, ""},
		{"outcome exclude and no pinned accept", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "exclude"}}
		}, ident.CodeHashMismatch},
		{"accept_fixed grants nothing", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "accept_fixed"}}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 1} }
		}, ""},
		{"attempt not selected", edit(func(m map[string]any) { attempt0(m)["selected"] = false }), ""},
		{"attempt not completed", edit(func(m map[string]any) { attempt0(m)["outcome"] = "failed" }), ""},
		{"attempt validation not ok", edit(func(m map[string]any) { attempt0(m)["sealed_validation_ok"] = false }), ""},
		{"attempt validation null", edit(func(m map[string]any) { attempt0(m)["sealed_validation_ok"] = nil }), ""},
		{"attempt role is not A", edit(func(m map[string]any) { attempt0(m)["role"] = "C" }), ""},
		{"attempt id escapes", edit(func(m map[string]any) { attempt0(m)["attempt_id"] = "../A-1" }), ident.CodePathEscape},
		{"seal sha differs from the freeze", func(o *g3fx.SuiteOpts) {
			o.Tamper = map[string]func([]byte) []byte{"private/attempts/A-1/seal.json": func(b []byte) []byte { return append(b, ' ') }}
		}, ident.CodeHashMismatch},
		{"seal schema", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditSeal = func(m map[string]any) { m["schema"] = "g3-seal/2" }
		}, ""},
		{"seal attempt id", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditSeal = func(m map[string]any) { m["attempt_id"] = "A-2" }
		}, ""},
		{"seal outcome", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditSeal = func(m map[string]any) { m["outcome"] = "failed" }
		}, ""},
		{"seal does not cover decisions", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditSeal = func(m map[string]any) { m["files"] = map[string]any{} }
		}, ident.CodeHashMismatch},
		{"decisions bytes changed, seal untouched", func(o *g3fx.SuiteOpts) {
			o.Tamper = map[string]func([]byte) []byte{"private/attempts/A-1/decisions.jsonl": func(b []byte) []byte {
				return bytes.Replace(b, []byte(`"reason":"r"`), []byte(`"reason":"s"`), 1)
			}}
		}, ident.CodeHashMismatch},
		{"decision schema", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "accept", Schema: "g3-decision/2"}}
		}, ""},
		{"decision outcome outside the enum", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "approve"}, accept("c-02")}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 1} }
		}, ""},
		{"decision candidate sha invalid", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{{Case: caseNR, Outcome: "accept", CandidateSHA: "nothex"}}
		}, ""},
		{"decision case id empty", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditDecisions = func(l [][]byte) [][]byte {
				return [][]byte{bytes.Replace(l[0], []byte(caseNR+suf), nil, 1)}
			}
		}, ""},
		{"identical duplicate decision", func(o *g3fx.SuiteOpts) {
			o.Arbiter.EditDecisions = func(l [][]byte) [][]byte { return append(l, l[0]) }
		}, ident.CodeDuplicateID},
		{"conflicting decisions for one case", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), {Case: caseNR, Outcome: "exclude"}}
		}, ident.CodeDuplicateID},
		{"duplicate selected attempt", edit(func(m map[string]any) {
			l := spl(m)["attempts"].(map[string]any)
			l["list"] = append(l["list"].([]any), attempt0(m))
		}), ident.CodeDuplicateID},
		{"pinned accept above the decisions", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 2} }), ""},
		{"pinned accept below the decisions", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), accept("c-02")}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 1} }
		}, ""},
		{"accept for a case outside the suite", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), {Case: "c-98", Outcome: "accept", CaseID: "ghost" + suf, CandidateSHA: zeroSHA}}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 2} }
		}, ident.CodeHashMismatch},
		{"unused accept: needs_review item has none", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept("c-02")}
		}, ident.CodeHashMismatch},
		{"positive count without any A attempt", edit(func(m map[string]any) { delete(spl(m), "attempts") }), ""},
		{"positive count with an empty attempt list", edit(func(m map[string]any) { spl(m)["attempts"] = map[string]any{"list": []any{}} }), ""},
		{"negative count", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": -1} }), ident.CodeStrictJSON},
		{"fractional count", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 1.5} }), ident.CodeStrictJSON},
		{"string count", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": "1"} }), ident.CodeStrictJSON},
		{"bool count", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": true} }), ident.CodeStrictJSON},
		{"count absent keeps the strict path", edit(func(m map[string]any) { delete(spl(m), "a_decisions") }), ident.CodeHashMismatch},
		{"count zero keeps the strict path", edit(func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 0} }), ident.CodeHashMismatch},
		{"rejected verdict with an accept", func(o *g3fx.SuiteOpts) {
			o.Items = nrItems(func(it []g3fx.Item) {
				for i := range it {
					if it[i].Case == caseNR {
						it[i].VerdictOutcome = "rejected"
					}
				}
			})
		}, ident.CodeHashMismatch},
		{"ambiguous verdict with an accept", func(o *g3fx.SuiteOpts) {
			o.Items = nrItems(func(it []g3fx.Item) {
				for i := range it {
					if it[i].Case == caseNR {
						it[i].VerdictOutcome = "ambiguous"
					}
				}
			})
		}, ident.CodeHashMismatch},
		{"a fixed version outside the chain is not an original", func(o *g3fx.SuiteOpts) {
			o.Items = nrItems(func(it []g3fx.Item) {
				for i := range it {
					if it[i].Case == caseNR {
						it[i].CandExtra = map[string]any{"fixed_from": zeroSHA}
					}
				}
			})
		}, ident.CodeHashMismatch},
		{"accept on a fixed chain case", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), accept("c-03")}
			o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 2} }
		}, ident.CodeHashMismatch},
		{"accept for a reverify_failed case", func(o *g3fx.SuiteOpts) {
			o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), {Case: "c-97", Outcome: "accept", CaseID: "c-97" + suf, CandidateSHA: zeroSHA}}
			o.EditFreeze = func(m map[string]any) {
				spl(m)["a_decisions"] = map[string]any{"accept": 2}
				spl(m)["chain"] = append(spl(m)["chain"].([]any), map[string]any{"case_id": "c-97" + suf, "disposition": "reverify_failed",
					"original_candidate_sha256": zeroSHA, "fixed_line_sha256": zeroSHA, "reverify_verdict_line_sha256": zeroSHA})
			}
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := arbFx(t, c.mod)
			l, err := open(fx, "eval", fx.FreezeSHA)
			if err == nil || l != nil {
				t.Fatalf("accepted (%v)", err)
			}
			if c.want != "" && ident.CodeOf(err) != c.want {
				t.Fatalf("code %q want %q (%v)", ident.CodeOf(err), c.want, err)
			}
			for _, leak := range []string{"Какой", g3fx.SentinelGold, g3fx.SentinelCase, "c-01", "reason"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error leaks %q: %v", leak, err)
				}
			}
		})
	}
}

func TestArbiterAcceptDoesNotBypassTheFixedChain(t *testing.T) {
	// c-03 is an A-fixed chain case: its suite item carries the fixed candidate and the accepted re-V.
	// An arbiter accept on the fixed candidate's sha must not count or pass anything.
	fx := arbFx(t, func(o *g3fx.SuiteOpts) {})
	pool, err := os.ReadFile(filepath.Join(fx.Root, "private/vars/V-eval-rever-candidates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fixedSHA := string(ident.HashBytes(bytes.TrimSuffix(pool, []byte("\n"))))
	fx = arbFx(t, func(o *g3fx.SuiteOpts) {
		o.Arbiter.Decisions = []g3fx.ArbDecision{accept(caseNR), {Case: "c-03", Outcome: "accept", CandidateSHA: fixedSHA}}
		o.EditFreeze = func(m map[string]any) { spl(m)["a_decisions"] = map[string]any{"accept": 2} }
	})
	if l, err := open(fx, "eval", fx.FreezeSHA); err == nil || l != nil {
		t.Fatalf("accept on a fixed chain item was honoured (%v)", err)
	}
}

func TestArbiterAcceptKeepsEveryNegativeJoin(t *testing.T) {
	mutItem := func(extra map[string]any) func(*g3fx.SuiteOpts) {
		return func(o *g3fx.SuiteOpts) {
			o.Items = nrItems(func(it []g3fx.Item) {
				for i := range it {
					if it[i].Case == caseNR {
						it[i].CandExtra = extra
					}
				}
			})
		}
	}
	editSuite := func(f func(m map[string]any)) func(*g3fx.SuiteOpts) {
		return func(o *g3fx.SuiteOpts) {
			o.EditSuite = func(ls [][]byte) [][]byte {
				for i, l := range ls {
					var m map[string]any
					_ = json.Unmarshal(l, &m)
					if strings.HasPrefix(m["case_id"].(string), caseNR) {
						f(m)
						ls[i], _ = json.Marshal(m)
					}
				}
				return ls
			}
		}
	}
	cases := map[string]struct {
		mod  func(*g3fx.SuiteOpts)
		want ident.Code
	}{
		"candidate split":         {mutItem(map[string]any{"split": "cal"}), ident.CodeSplitMismatch},
		"candidate scope sha":     {mutItem(map[string]any{"scope_manifest_sha": string(ident.HashBytes([]byte("s")))}), ident.CodeScopeMismatch},
		"candidate language":      {mutItem(map[string]any{"language": "en"}), ident.CodeHashMismatch},
		"candidate category":      {mutItem(map[string]any{"primary_category": "temporal"}), ident.CodeHashMismatch},
		"candidate answerability": {mutItem(map[string]any{"answerability": "absent_no_support"}), ident.CodeHashMismatch},
		"suite category":          {editSuite(func(m map[string]any) { m["primary_category"] = "temporal" }), ident.CodeHashMismatch},
		"suite language":          {editSuite(func(m map[string]any) { m["language"] = "en" }), ident.CodeHashMismatch},
		"suite answerability":     {editSuite(func(m map[string]any) { m["answerability"] = "absent_false_premise" }), ident.CodeHashMismatch},
		"verdict of another candidate": {editSuite(func(m map[string]any) {
			m["verdict_sha256"] = string(ident.HashBytes([]byte("v")))
		}), ident.CodeHashMismatch},
		"empty query": {mutItem(map[string]any{"query": "  "}), ident.CodeStrictJSON},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fx := arbFx(t, c.mod)
			l, err := open(fx, "eval", fx.FreezeSHA)
			if err == nil || l != nil {
				t.Fatal("accepted")
			}
			if ident.CodeOf(err) != c.want {
				t.Fatalf("code %q want %q (%v)", ident.CodeOf(err), c.want, err)
			}
		})
	}
	// the split of the opened suite itself
	fx := arbFx(t, nil)
	if _, err := suite.Open(context.Background(), fx.Root, "cal", fx.FreezeSHA); ident.CodeOf(err) != ident.CodeSplitMismatch {
		t.Fatalf("other split: %v", err)
	}
}

func TestArbiterArtifactsAreNotReadWithoutAPositiveCount(t *testing.T) {
	// count 0: the A files are never opened, even when broken
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Conversations: convs, Arbiter: &g3fx.ArbiterOpts{Decisions: []g3fx.ArbDecision{{Case: "c-02", Outcome: "exclude"}}},
		Tamper: map[string]func([]byte) []byte{
			"private/attempts/A-1/seal.json":       func([]byte) []byte { return []byte("not json") },
			"private/attempts/A-1/decisions.jsonl": func([]byte) []byte { return []byte("not json") },
		}})
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil || l.ArbiterAccepts() != 0 {
		t.Fatalf("%v", err)
	}
	// no A attempt, no key at all: the old fixture shape
	fx = g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convs})
	if l, err := open(fx, "cal", fx.FreezeSHA); err != nil || l.ArbiterAccepts() != 0 {
		t.Fatalf("%v", err)
	}
}
