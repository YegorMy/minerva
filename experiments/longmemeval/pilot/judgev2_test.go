package pilot

import (
	"strings"
	"testing"
)

func TestParseJudgeEnvelopeAcceptsBothFieldOrdersAndNeverGatesOnExplanation(t *testing.T) {
	cases := []struct {
		name, payload, verdict string
		diag                   string
	}{
		{"explanation first", `{"explanation":"uses the stated concert","verdict":"yes"}`, "yes", ""},
		{"verdict first", `{"verdict":"no","explanation":"too generic"}`, "no", ""},
		{"missing explanation", `{"verdict":"yes"}`, "yes", DiagExplanationMissing},
		{"empty explanation", `{"verdict":"no","explanation":"  "}`, "no", DiagExplanationEmpty},
		{"long explanation", `{"verdict":"yes","explanation":"` + strings.Repeat("x", JudgeV2ExplanationSoftMax+1) + `"}`, "yes", DiagExplanationLong},
		{"non-string explanation", `{"verdict":"no","explanation":["a"]}`, "no", DiagExplanationType},
		{"extra field", `{"verdict":"yes","explanation":"ok","confidence":3}`, "yes", ""},
	}
	for _, c := range cases {
		env, ok := ParseJudgeEnvelope([]byte(c.payload))
		if !ok || ParseVerdict(env.Verdict) != Verdict(c.verdict) {
			t.Errorf("%s: ok=%v %+v", c.name, ok, env)
			continue
		}
		if c.diag == "" && len(env.Diagnostics) != 0 || c.diag != "" && (len(env.Diagnostics) != 1 || env.Diagnostics[0] != c.diag) {
			t.Errorf("%s: diagnostics %v, want %q", c.name, env.Diagnostics, c.diag)
		}
	}
	for _, bad := range []string{`{"explanation":"x"}`, `{"verdict":3}`, `[]`, `not json`, ``} {
		if _, ok := ParseJudgeEnvelope([]byte(bad)); ok {
			t.Errorf("%q yielded a verdict", bad)
		}
	}
	// A free-string verdict that does not parse keeps its raw text for the unparsed evidence.
	env, ok := ParseJudgeEnvelope([]byte(`{"explanation":"unsure","verdict":"maybe"}`))
	if !ok || env.Verdict != "maybe" || ParseVerdict(env.Verdict) != VerdictUnparsed {
		t.Fatalf("%+v", env)
	}
}

func TestJudgeV2ProtocolFailureIsOnlyConfirmedProtocolCodes(t *testing.T) {
	for code, want := range map[string]bool{"malformed_json": true, "schema_violation": true, "transport": false, "unknown_outcome": false,
		"http_status": false, "output_too_large": false, "refusal": false, "truncated": false, "cancelled": false, "": false} {
		if JudgeV2ProtocolFailure(code) != want {
			t.Errorf("%q: want %v", code, want)
		}
	}
}

func v2Snap() V2Snapshot {
	k := func(c string) CellKey { return CellKey{Case: c, Representation: Raw} }
	s := V2Snapshot{Schema: JudgeV2SnapshotSchema, ParentManifestSHA256: "pm", ParentReportSHA256: "pr", AnswerJournals: map[string]string{"raw": "h"}, OldJudgeJournal: "oj",
		Entries: []V2Entry{
			{Key: k("a"), Eligible: true, ParentTask: "t", ParentAttempt: 1, ParentAttemptID: "x", HypothesisSHA256: "h", QuestionSHA256: "q", GoldSHA256: "g", PromptID: PromptDefault, OldOutcome: "yes"},
			{Key: k("b"), PromptID: PromptDefault, OldOutcome: "unrun"},
		}}
	s.SortEntries()
	return s
}

func TestV2SnapshotValidation(t *testing.T) {
	if err := v2Snap().Validate(); err != nil {
		t.Fatal(err)
	}
	if s := v2Snap(); s.Eligible() != 1 || len(s.Keys()) != 2 {
		t.Fatal("counts")
	}
	for name, mut := range map[string]func(*V2Snapshot){
		"duplicate key":        func(s *V2Snapshot) { s.Entries = append(s.Entries, s.Entries[1]) },
		"eligible incomplete":  func(s *V2Snapshot) { s.Entries[0].HypothesisSHA256 = "" },
		"unrun carries answer": func(s *V2Snapshot) { s.Entries[1].HypothesisSHA256 = "h" },
		"unsorted":             func(s *V2Snapshot) { s.Entries[0], s.Entries[1] = s.Entries[1], s.Entries[0] },
		"no journal pins":      func(s *V2Snapshot) { s.AnswerJournals = nil },
		"wrong schema":         func(s *V2Snapshot) { s.Schema = "x" },
		"no old journal pin":   func(s *V2Snapshot) { s.OldJudgeJournal = "" },
		"no old outcome":       func(s *V2Snapshot) { s.Entries[0].OldOutcome = "" },
	} {
		s := v2Snap()
		mut(&s)
		if s.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func v2Manifest() JudgeV2Manifest {
	return JudgeV2Manifest{Schema: JudgeV2ManifestSchema, ParentManifestSHA256: "pm", ParentReportSHA256: "pr", SnapshotSHA256: "s", Scheduled: JudgeV2Scheduled,
		Eligible: JudgeV2Eligible, ProfileID: "haiku", ProfileSHA256: "p", Model: "haiku", Label: JudgeLabel, PromptSetSHA256: "a", InputTemplateSHA256: "b",
		SchemaSHA256: "c", ParserID: JudgeParserID, EnvelopeID: JudgeV2EnvelopeID, GoldFormatID: GoldFormatID, RetryPolicyID: JudgeV2RetryPolicyID,
		IdentitySHA256: "i", Stage: JudgeV2Stage, ParentStage: "judge", Concurrency: 2, MaxAttempts: 3, MaxCalls: 300, TimeoutSeconds: 60,
		Build: BuildPin{BinarySHA256: "bin", SourceRev: "rev"}}
}

func TestJudgeV2ManifestCapsAndScope(t *testing.T) {
	if err := v2Manifest().ValidatePilot(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*JudgeV2Manifest){
		"concurrency 3":        func(m *JudgeV2Manifest) { m.Concurrency = 3 },
		"4 attempts":           func(m *JudgeV2Manifest) { m.MaxAttempts = 4 },
		"cap below eligible":   func(m *JudgeV2Manifest) { m.MaxCalls = 239 },
		"cap above 300":        func(m *JudgeV2Manifest) { m.MaxCalls = 301 },
		"reuses parent stage":  func(m *JudgeV2Manifest) { m.Stage = "judge" },
		"stage name changed":   func(m *JudgeV2Manifest) { m.Stage = "judge-x" },
		"dirty build":          func(m *JudgeV2Manifest) { m.Build.Dirty = true },
		"no template pin":      func(m *JudgeV2Manifest) { m.InputTemplateSHA256 = "" },
		"no parent report pin": func(m *JudgeV2Manifest) { m.ParentReportSHA256 = "" },
	} {
		m := v2Manifest()
		mut(&m)
		if m.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	m := v2Manifest()
	m.Scheduled, m.Eligible = 10, 9
	if m.Validate() != nil || m.ValidatePilot() == nil {
		t.Error("the pilot needs 250/240")
	}
	a, _ := v2Manifest().SHA256()
	m = v2Manifest()
	m.IdentitySHA256 = "other"
	if b, _ := m.SHA256(); a == b {
		t.Error("manifest hash must bind the identity")
	}
}
