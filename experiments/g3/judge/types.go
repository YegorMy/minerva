// Package judge holds the blind side of G3 judging for slice 2: the judge identity, the
// blind-packet allowlist, the judge plan with its private links, the sealed O2 sample, the
// strict verdict parser and the g3-judge/1 rubric. Judge execution, calibration and
// comparison are slice 3.
package judge

import (
	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/question"
	"github.com/YegorMy/minerva/experiments/g3/suite"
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
	// EvalScope is the judge scope of the eval run: its calls cap is sealed from the number of
	// scheduled tasks of the frozen answer plan (JudgePlan.Scheduled), not a constant.
	EvalScope   = "g3-eval-judge"
	MaxAttempts = 3

	// ReferenceScope is the separate scope of a reference judge (the Sonnet secondary
	// reference): its own plan, calls cap, sub-cap and results. It is never a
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
	// Scheduled is set for an eval plan only: the number of scheduled tasks of the frozen answer
	// plan, from which the sealed calls cap of EvalScope is derived (3 attempts each). It is 0 and
	// absent from the JSON of every cal, reference and synthetic plan.
	Scheduled int `json:",omitempty"`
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
	// Policy v2 only (all omitted for the legacy policy, whose JSON and sample id are unchanged):
	PolicyVersion int           `json:",omitempty"`
	PerCell       int           `json:",omitempty"`
	CoreTarget    int           `json:",omitempty"` // sum of the per-cell core quotas
	Cells         []O2CellQuota `json:",omitempty"`
}

// O2CellQuota is the explicit account of one cell of a v2 sample. Shortages are recorded, never padded.
type O2CellQuota struct {
	Cell                     string
	Requested, CoreRequested int
	Eligible, EligibleCore   int // pool sizes of the cell in the plan (counts only)
	Selected                 int // every packet picked in the cell
	SelectedCore             int // FINAL: every picked non-abstained non-empty packet, stage A and stage B
	Shortage                 int // Requested - Selected
}

// CoreShortfall is how many of the requested core positions the final sample could not fill.
func (q O2CellQuota) CoreShortfall() int {
	if d := q.CoreRequested - q.SelectedCore; d > 0 {
		return d
	}
	return 0
}

// StratumMeta is the metadata-only stratification input (never a verdict or a winner).
type StratumMeta struct {
	Cell, Category, Answerability string
	Abstained                     bool
	Empty                         bool // strings.TrimSpace(answer) == "": structural, derived from the stored answer text; policy v2 only
}

// O2Policy is the pinned selection policy. Version 0 or 1 is the legacy greedy policy (N only).
// Version 2 gives every listed cell PerCell positions, the first Core of them from non-abstained
// non-empty answers; N is then derived (PerCell*len(Cells)) and must be 0 or equal to it.
type O2Policy struct {
	N       int
	Version int
	Cells   []string
	PerCell int
	Core    int
}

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
