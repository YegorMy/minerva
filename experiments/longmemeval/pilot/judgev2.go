package pilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Judge v2 is a SEPARATE judge run over the frozen accepted answers of a finished pilot run.
// It never changes the parent run, its report or its journals; it has its own root, manifest,
// journals and subscription-call scope.

// Judge v2 constants.
const (
	JudgeV2ManifestSchema = "lme-judge-v2/1"
	JudgeV2SnapshotSchema = "lme-judge-v2-snapshot/1"
	JudgeV2Stage          = "judge-v2" // ledger stage; its call cap is separate from the parent "judge" stage
	JudgeV2EnvelopeID     = "lme-judge-envelope/1"
	JudgeV2RetryPolicyID  = "lme-judge-retry/2" // retry only confirmed protocol failures
	JudgeV2MaxCalls       = 300                 // additional subscription calls on top of the parent judge calls
	JudgeV2MaxConcurrency = 2
	JudgeV2Scheduled      = 250 // pilot snapshot: scheduled keys
	JudgeV2Eligible       = 240 // pilot snapshot: accepted hypotheses

	// JudgeV2ExplanationSoftMax is the diagnostic length bound (runes) of the explanation. It
	// only sets a flag; it never gates a parsed verdict.
	JudgeV2ExplanationSoftMax = 600
)

// Diagnostic flags of the explanation. They are never a second correctness gate.
const (
	DiagExplanationMissing = "explanation_missing"
	DiagExplanationEmpty   = "explanation_empty"
	DiagExplanationLong    = "explanation_long"
	DiagExplanationType    = "explanation_not_string"
)

// JudgeEnvelope is the extracted content of a judge v2 JSON response. Field order in the JSON
// object is irrelevant: the parser accepts both orders and does not claim to know the order in
// which the model decided.
type JudgeEnvelope struct {
	Verdict     string   `json:"verdict"`     // bounded free string, judged by ParseVerdict
	Explanation string   `json:"explanation"` // diagnostic only
	Diagnostics []string `json:"diagnostics,omitempty"`
}

// ParseJudgeEnvelope extracts verdict and explanation from a response payload. ok is false only
// when no verdict string can be extracted at all (not an object, verdict absent or not a string).
// A defective explanation (missing, empty, non-string, long) yields diagnostics, never ok=false.
func ParseJudgeEnvelope(payload []byte) (JudgeEnvelope, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil {
		return JudgeEnvelope{}, false
	}
	vr, has := m["verdict"]
	if !has {
		return JudgeEnvelope{}, false
	}
	var env JudgeEnvelope
	if json.Unmarshal(vr, &env.Verdict) != nil {
		return JudgeEnvelope{}, false
	}
	er, has := m["explanation"]
	switch {
	case !has:
		env.Diagnostics = append(env.Diagnostics, DiagExplanationMissing)
	case json.Unmarshal(er, &env.Explanation) != nil:
		env.Diagnostics = append(env.Diagnostics, DiagExplanationType)
	case strings.TrimSpace(env.Explanation) == "":
		env.Diagnostics = append(env.Diagnostics, DiagExplanationEmpty)
	case utf8.RuneCountInString(env.Explanation) > JudgeV2ExplanationSoftMax:
		env.Diagnostics = append(env.Diagnostics, DiagExplanationLong)
	}
	return env, true
}

// JudgeV2ProtocolFailure reports whether a non-ok judge attempt is a CONFIRMED protocol failure
// that may be retried: the runner could not extract one strict JSON object that carries the
// required verdict field. Transport, unknown outcome, refusal, truncation, size and every other
// code keep the terminal policy.
func JudgeV2ProtocolFailure(code string) bool {
	return code == "malformed_json" || code == "schema_violation"
}

// ---- parent snapshot ----

// V2Entry pins one scheduled key of the parent run. Eligible keys carry the exact accepted
// parent attempt and the hashes of the three texts the judge sees; the others are explicit
// unrun keys and carry nothing.
type V2Entry struct {
	Key              CellKey `json:"key"`
	Eligible         bool    `json:"eligible"`
	ParentTask       string  `json:"parent_task,omitempty"`
	ParentAttempt    int     `json:"parent_attempt,omitempty"`
	ParentAttemptID  string  `json:"parent_attempt_id,omitempty"`
	HypothesisSHA256 string  `json:"hypothesis_sha256,omitempty"` // exact bytes of the text the judge sees
	QuestionSHA256   string  `json:"question_sha256,omitempty"`
	GoldSHA256       string  `json:"gold_sha256,omitempty"` // FormatGold output
	PromptID         string  `json:"prompt_id,omitempty"`
	// OldOutcome is the parent judge's outcome for the key (yes, no, or its non-parsed state; missing
	// when it has no record): the pinned baseline of every old/new comparison.
	OldOutcome string `json:"old_outcome"`
}

// V2Snapshot is the immutable evidence of the parent run a judge v2 run is bound to.
type V2Snapshot struct {
	Schema               string            `json:"schema"`
	ParentManifestSHA256 string            `json:"parent_manifest_sha256"`
	ParentReportSHA256   string            `json:"parent_report_sha256"`
	AnswerJournals       map[string]string `json:"answer_journal_sha256"` // cell name -> sha256 of its answer journal bytes
	OldJudgeJournal      string            `json:"old_judge_journal_sha256"`
	Entries              []V2Entry         `json:"entries"` // sorted by key
}

// Eligible counts the entries with an accepted answer.
func (s V2Snapshot) Eligible() int {
	n := 0
	for _, e := range s.Entries {
		if e.Eligible {
			n++
		}
	}
	return n
}

// Keys returns the scheduled keys in snapshot order.
func (s V2Snapshot) Keys() []CellKey {
	out := make([]CellKey, len(s.Entries))
	for i, e := range s.Entries {
		out[i] = e.Key
	}
	return out
}

// Validate checks the structure: unique, sorted, valid keys; eligible entries complete;
// ineligible entries empty. Counts are checked against the manifest by the caller.
func (s V2Snapshot) Validate() error {
	if s.Schema != JudgeV2SnapshotSchema {
		return fmt.Errorf("judge v2 snapshot: schema %q", s.Schema)
	}
	if s.ParentManifestSHA256 == "" || s.ParentReportSHA256 == "" || len(s.AnswerJournals) == 0 {
		return errors.New("judge v2 snapshot: parent manifest, report and answer journal hashes are required")
	}
	if s.OldJudgeJournal == "" {
		return errors.New("judge v2 snapshot: the old judge journal pin is required")
	}
	for c, h := range s.AnswerJournals {
		if c == "" || h == "" {
			return errors.New("judge v2 snapshot: empty journal pin")
		}
	}
	seen := map[CellKey]bool{}
	for i, e := range s.Entries {
		if err := e.Key.Validate(); err != nil {
			return fmt.Errorf("judge v2 snapshot: %w", err)
		}
		if seen[e.Key] {
			return fmt.Errorf("judge v2 snapshot: duplicate key %s", e.Key)
		}
		seen[e.Key] = true
		if i > 0 && s.Entries[i-1].Key.String() >= e.Key.String() {
			return errors.New("judge v2 snapshot: entries must be sorted by key")
		}
		if e.OldOutcome == "" {
			return fmt.Errorf("judge v2 snapshot: key %s lacks its old judge outcome", e.Key)
		}
		full := e.ParentTask != "" && e.ParentAttempt >= 1 && e.ParentAttemptID != "" && e.HypothesisSHA256 != "" &&
			e.QuestionSHA256 != "" && e.GoldSHA256 != "" && e.PromptID != ""
		if e.Eligible && !full {
			return fmt.Errorf("judge v2 snapshot: eligible key %s lacks its parent linkage or hashes", e.Key)
		}
		if !e.Eligible && (e.ParentTask != "" || e.ParentAttempt != 0 || e.HypothesisSHA256 != "") {
			return fmt.Errorf("judge v2 snapshot: unrun key %s carries an answer", e.Key)
		}
	}
	return nil
}

// SHA256 is the canonical hash of the snapshot (JSON with sorted map keys).
func (s V2Snapshot) SHA256() (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// SortEntries orders the entries by key.
func (s *V2Snapshot) SortEntries() {
	sort.Slice(s.Entries, func(i, j int) bool { return s.Entries[i].Key.String() < s.Entries[j].Key.String() })
}

// ---- manifest ----

// JudgeV2Manifest is the immutable identity of one judge v2 run.
type JudgeV2Manifest struct {
	Schema               string `json:"schema"`
	ParentManifestSHA256 string `json:"parent_manifest_sha256"`
	ParentReportSHA256   string `json:"parent_report_sha256"`
	SnapshotSHA256       string `json:"snapshot_sha256"`
	Scheduled            int    `json:"scheduled"`
	Eligible             int    `json:"eligible"`

	ProfileID     string `json:"profile_id"`
	ProfileSHA256 string `json:"profile_sha256"`
	Model         string `json:"model"`
	Label         string `json:"label"` // must equal JudgeLabel

	// Everything the judge sees or parses is bound: instruction texts, input template, schema,
	// parsers and the retry policy. IdentitySHA256 is their combined hash.
	PromptSetSHA256     string `json:"prompt_set_sha256"`
	InputTemplateSHA256 string `json:"input_template_sha256"`
	SchemaSHA256        string `json:"schema_sha256"`
	ParserID            string `json:"parser_id"`
	EnvelopeID          string `json:"envelope_id"`
	GoldFormatID        string `json:"gold_format_id"`
	RetryPolicyID       string `json:"retry_policy_id"`
	IdentitySHA256      string `json:"identity_sha256"`

	Stage          string   `json:"stage"`
	ParentStage    string   `json:"parent_stage"` // the parent judge ledger stage whose calls are NOT reset
	Concurrency    int      `json:"concurrency"`
	MaxAttempts    int      `json:"max_attempts"` // total attempts per task
	MaxCalls       int      `json:"max_calls"`    // additional subscription calls of the v2 stage
	TimeoutSeconds int      `json:"timeout_seconds"`
	Build          BuildPin `json:"build"`
}

// Validate checks the structural constants. Counts are checked for the pilot by ValidatePilot.
func (m JudgeV2Manifest) Validate() error {
	switch {
	case m.Schema != JudgeV2ManifestSchema:
		return fmt.Errorf("judge v2 manifest: schema %q", m.Schema)
	case m.ParentManifestSHA256 == "" || m.ParentReportSHA256 == "" || m.SnapshotSHA256 == "":
		return errors.New("judge v2 manifest: parent manifest, report and snapshot hashes are required")
	case m.ProfileID == "" || m.ProfileSHA256 == "" || m.Model == "":
		return errors.New("judge v2 manifest: judge profile is required")
	case m.Label != JudgeLabel:
		return errors.New("judge v2 manifest: label must be " + JudgeLabel)
	case m.PromptSetSHA256 == "" || m.InputTemplateSHA256 == "" || m.SchemaSHA256 == "" || m.ParserID == "" || m.EnvelopeID == "" ||
		m.GoldFormatID == "" || m.RetryPolicyID == "" || m.IdentitySHA256 == "":
		return errors.New("judge v2 manifest: prompt, input template, schema, parser and identity pins are required")
	case m.Stage != JudgeV2Stage || m.ParentStage == "" || m.ParentStage == m.Stage:
		return errors.New("judge v2 manifest: the v2 stage must be its own scope, distinct from the parent judge stage")
	case m.Concurrency < 1 || m.Concurrency > JudgeV2MaxConcurrency:
		return fmt.Errorf("judge v2 manifest: concurrency %d out of range 1..%d", m.Concurrency, JudgeV2MaxConcurrency)
	case m.MaxAttempts < 1 || m.MaxAttempts > JudgeMaxAttempts:
		return fmt.Errorf("judge v2 manifest: max attempts %d out of range 1..%d", m.MaxAttempts, JudgeMaxAttempts)
	case m.Scheduled < 1 || m.Eligible < 1 || m.Eligible > m.Scheduled:
		return errors.New("judge v2 manifest: bad scheduled/eligible counts")
	case m.MaxCalls < m.Eligible || m.MaxCalls > JudgeV2MaxCalls:
		return fmt.Errorf("judge v2 manifest: max calls %d must cover the %d eligible tasks and not exceed %d", m.MaxCalls, m.Eligible, JudgeV2MaxCalls)
	case m.TimeoutSeconds < 1:
		return errors.New("judge v2 manifest: timeout is required")
	case m.Build.BinarySHA256 == "" || m.Build.SourceRev == "" || m.Build.Dirty:
		return errors.New("judge v2 manifest: a clean pinned build is required")
	}
	return nil
}

// ValidatePilot additionally pins the pilot counts: 250 scheduled keys, 240 eligible.
func (m JudgeV2Manifest) ValidatePilot() error {
	if err := m.Validate(); err != nil {
		return err
	}
	if m.Scheduled != JudgeV2Scheduled || m.Eligible != JudgeV2Eligible {
		return fmt.Errorf("judge v2 manifest: the pilot needs %d scheduled / %d eligible, got %d / %d", JudgeV2Scheduled, JudgeV2Eligible, m.Scheduled, m.Eligible)
	}
	return nil
}

// SHA256 is the canonical manifest hash.
func (m JudgeV2Manifest) SHA256() (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
