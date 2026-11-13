package eval

import (
	"context"
	"strings"
	"testing"
)

func loadedSuite(t *testing.T) *Suite {
	t.Helper()
	s, err := Load(context.Background(), "../../testdata/eval/m0a/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestM0aPublicAPIContractsAndBaseline(t *testing.T) {
	s := loadedSuite(t)
	report := Run(context.Background(), s, Options{CodeRevision: "test"})
	if report.Failed() {
		t.Fatal(report.Markdown(), report.Cases)
	}
	if len(report.Cases) != len(s.Cases) {
		t.Fatal("incomplete run")
	}
	for _, r := range report.Cases {
		if len(r.Checks) == 0 {
			t.Fatalf("%s has no contract checks", r.CaseID)
		}
		switch r.CaseID {
		case "B0-morphology", "B0-cross-language":
			if r.Outcome != "measured" || r.Metrics.Hit == nil || *r.Metrics.Hit {
				t.Fatalf("expected measured literal miss: %+v", r)
			}
		case "B0-ru", "B0-en", "B0-identifier":
			if r.Metrics.CompleteSupport == nil || !*r.Metrics.CompleteSupport {
				t.Fatalf("expected literal support: %+v", r)
			}
		case "B0-absence":
			if r.Metrics.CorrectAbsence == nil || !*r.Metrics.CorrectAbsence {
				t.Fatalf("bad absence: %+v", r)
			}
		}
	}
}

// Negative controls make sure the harness detects a wrong quote and ancestry,
// rather than simply celebrating successful calls into the implementation.
func TestIndependentGoldDisagreementFails(t *testing.T) {
	for _, kind := range []string{"span", "branch", "lifecycle"} {
		t.Run(kind, func(t *testing.T) {
			s := loadedSuite(t)
			for _, c := range s.Cases {
				if c.Kind != kind {
					continue
				}
				if kind == "span" || kind == "lifecycle" {
					c.Quote.Text = strings.Repeat("x", len(c.Quote.Text))
					c.RevisedCorpus = ""
				} else {
					c.Branch.Events[2].Parent = "a1"
				}
				s.Cases = []Case{c}
				break
			}
			report := Run(context.Background(), s, Options{})
			if !report.Failed() || report.Cases[0].Outcome != "failed" {
				t.Fatalf("bad gold passed: %+v", report.Cases)
			}
		})
	}
}

func TestMissingGoldIsNotMeasuredAsRetrievalMiss(t *testing.T) {
	s := loadedSuite(t)
	c := s.Cases[6]
	c.Supports = [][]SourceKey{{{Conversation: "conv-eval", Event: "missing"}}}
	s.Cases = []Case{c}
	r := Run(context.Background(), s, Options{})
	if !r.Failed() || r.Cases[0].ErrorCode != "gold_source_missing" || r.Cases[0].Metrics.Hit != nil {
		t.Fatalf("%+v", r.Cases)
	}
}

func TestCancellationReportsUnrunCases(t *testing.T) {
	s := loadedSuite(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := Run(ctx, s, Options{Observe: func(Result) { cancel() }})
	if !r.Failed() || r.Cases[0].Outcome != "passed" {
		t.Fatalf("%+v", r.Cases)
	}
	for _, c := range r.Cases[1:] {
		if c.Outcome != "not_run" || c.ErrorCode != "cancelled" {
			t.Fatalf("%+v", c)
		}
	}
}

func TestM0bPublicAPIProfiles(t *testing.T) {
	for _, profile := range []string{ProfileB1, ProfileB3Contract} {
		t.Run(profile, func(t *testing.T) {
			report := Run(context.Background(), loadedSuite(t), Options{Profile: profile, CodeRevision: "test"})
			if report.Failed() {
				t.Fatal(report.Markdown(), report.Cases)
			}
			if report.Manifest.Profile != profile || report.Manifest.MaxTokens == nil || *report.Manifest.MaxTokens != evidenceBudget || report.Manifest.ProviderUsage != nil {
				t.Fatalf("manifest: %+v", report.Manifest)
			}
			for _, c := range report.Cases {
				if c.Kind == "search" || c.Kind == "lifecycle" || c.Kind == "isolation" {
					if len(c.Builds) == 0 {
						t.Fatalf("%s did not build an index", c.CaseID)
					}
				}
				if c.Kind != "search" {
					continue
				}
				if c.Evidence == nil || len(c.Evidence.Coverage.Routes) != 3 {
					t.Fatalf("missing evidence: %+v", c)
				}
				if profile == ProfileB3Contract {
					if c.Metrics.Hit != nil || c.Metrics.CompleteSupport != nil || c.Metrics.CorrectAbsence != nil || c.Outcome != "passed" {
						t.Fatalf("fake claimed quality: %+v", c)
					}
					continue
				}
				if c.CaseID == "B0-morphology" {
					lexical := false
					for _, h := range c.Evidence.Hits {
						for _, route := range h.Routes {
							lexical = lexical || route == "lexical"
						}
					}
					if !lexical || c.Metrics.CompleteSupport == nil || !*c.Metrics.CompleteSupport {
						t.Fatalf("morphology not retrieved: %+v", c)
					}
				}
				if c.CaseID == "B0-cross-language" && (c.Metrics.Hit == nil || *c.Metrics.Hit) {
					t.Fatalf("lexical cross-language claim: %+v", c)
				}
			}
		})
	}
}

func TestEvidenceProfilesKeepIndependentGoldChecks(t *testing.T) {
	for _, profile := range []string{ProfileB1, ProfileB3Contract} {
		s := loadedSuite(t)
		for _, c := range s.Cases {
			if c.Kind == "lifecycle" {
				c.Quote.Text = strings.Repeat("x", len(c.Quote.Text))
				s.Cases = []Case{c}
				break
			}
		}
		r := Run(context.Background(), s, Options{Profile: profile})
		if !r.Failed() || r.Cases[0].Outcome != "failed" {
			t.Fatalf("%s: bad gold passed: %+v", profile, r.Cases)
		}
	}
}

func TestUnknownProfileIsNotSilentlyB0(t *testing.T) {
	r := Run(context.Background(), loadedSuite(t), Options{Profile: "unknown"})
	if !r.Failed() {
		t.Fatal("unknown profile succeeded")
	}
	for _, c := range r.Cases {
		if c.ErrorCode != "unsupported_profile" {
			t.Fatalf("%+v", c)
		}
	}
}
