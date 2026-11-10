// Package judge holds the blind side of G3 judging for slice 2: the judge identity, the
// blind-packet allowlist, the judge plan with its private links, the sealed O2 sample, the
// strict verdict parser and the g3-judge/1 rubric. Judge execution, calibration and
// comparison are slice 3.
package judge

import (
	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/question"
	"aluna/minerva/experiments/g3/suite"
)

// Version is the judge protocol version.
const Version = "g3-judge/1"

// Caps (acceptance §7): judge output ≤8 KiB, judge input with instructions ≤128 KiB.
const (
	MaxOutputBytes     = 8 << 10
	MaxInputBytes      = 128 << 10
	MaxExplanationRune = 2000
	// BudgetScope is shared by every judge version of the cal run: one calls cap of 705.
	BudgetScope = "g3-cal-judge"
	CallsCap    = 705
	MaxAttempts = 3

	// ReferenceScope is the separate scope of a reference judge (the Sonnet secondary
	// reference): its own plan, calls cap, sub-cap, allocation and results. It is never a
	// fallback for the primary judge.
	ReferenceScope    = "g3-cal-judge-ref"
	ReferenceStage    = "judge-reference"
	ReferenceCallsCap = 300
)

// JudgeIdentity pins everything that decides a verdict. A name alone is not an identity.
type JudgeIdentity struct {
	Version                                                                                              string
	PromptSetSHA, InputTemplateSHA, SchemaSHA, ParserSHA, RetryPolicySHA, RubricSetSHA, RunnerProfileSHA ident.SHA256
}

// JudgePricingBinding ties an API judge to the pricing facts of its stage. The identity hash
// stays the SHA of the exact profile bytes; pricing is looked up with the semantic digest of the
// effective runner profile (what the backend reports), not with the settings bytes.
type JudgePricingBinding struct {
	SemanticProfileDigest string
	PriceTableID          string
}

// BlindPacket is the only thing a model judge sees. Nothing else may be added: no arm, cell,
// extractor, model, cost, path, citation, context item, task id, old verdict or attempt.
type BlindPacket struct {
	BlindID       string   `json:"blind_id"`
	Query         string   `json:"query"`
	Required      []string `json:"required_claims"`
	Prohibited    []string `json:"prohibited_claims"`
	Answerability string   `json:"answerability"`
	Rubric        string   `json:"rubric"`
	Answer        string   `json:"answer"`
	Abstained     bool     `json:"abstained"`
}

// O2Packet is a BlindPacket plus the fixed gold support for the question (acceptance §7).
// The support is never taken from the answer's citations and carries no system label.
type O2Packet struct {
	BlindPacket
	SupportText []string `json:"support_text"`
}

// GoldLookup is the private side the composition root provides (suite.Loaded plus the store).
type GoldLookup interface {
	Gold(id question.OpaqueID) (suite.Gold, bool)
	Category(id question.OpaqueID) (string, bool)
	SupportText(id question.OpaqueID) ([]string, error)
}

// HMACKey is the private blind key; only its commitment is public.
type HMACKey []byte

// PacketLink is private: it binds a blind id to its task, answer, gold and packet.
type PacketLink struct {
	BlindID, TaskID, Cell                                   string
	AnswerPlanID, AnswerSHA, AttemptSHA, GoldSHA, PacketSHA ident.SHA256
}

// JudgePlan is immutable once sealed; its parent is the answer plan.
type JudgePlan struct {
	JudgePlanID, AnswerPlanID ident.SHA256
	Judge                     JudgeIdentity
	Pricing                   *JudgePricingBinding `json:"Pricing,omitempty"` // API judges only; outside the identity hash
	BudgetScope               string
	SeedCommitment            ident.SHA256
	Links                     []PacketLink
	JudgeTaskIDs              []string
	O2                        O2SampleManifest
}

// SampleEntry is one selected O2 packet.
type SampleEntry struct {
	BlindID, AnswerTaskID string
	AnswerSHA             ident.SHA256
}

// O2SampleManifest is sealed before any label exists. Requested and Available record the
// factual counts: a missing stratum is recorded, never fabricated.
type O2SampleManifest struct {
	SampleID, AnswerPlanID, PolicySHA, SeedCommitment ident.SHA256
	Requested, Available                              int
	Selected                                          []SampleEntry
}

// StratumMeta is the metadata-only stratification input (never a verdict or a winner).
type StratumMeta struct {
	Cell, Category, Answerability string
	Abstained                     bool
}

// O2Policy is the pinned selection policy.
type O2Policy struct{ N int }

// ParseError says why a judge output is unparsed. It never carries output text.
type ParseError struct{ Reason string }

func (e *ParseError) Error() string { return "unparsed: " + e.Reason }

// Parsed is a verdict with its explanation and any explanation defect (a defect never turns
// a parsed verdict into a reason to call again).
type Parsed struct {
	Verdict           string // yes | no
	Explanation       string
	ExplanationDefect string // "", missing, not_string, too_long
}

// SyntheticCase is one pre-written critical counterexample for the calibration gate.
type SyntheticCase struct {
	Name     string      `json:"name"`
	Category string      `json:"category"`
	Packet   BlindPacket `json:"packet"`
	Expected string      `json:"expected"`
}
