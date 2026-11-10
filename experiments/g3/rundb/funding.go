package rundb

import "errors"

// Funding sources.
const (
	FundingG3OpenAI  = "g3-openai"
	FundingAnthropic = "anthropic"

	// G3TotalCapPico is the default G3 aggregate budget ($40).
	G3TotalCapPico = 40_000_000_000_000
	// AnthropicTotalCapPico is the separate Anthropic API credit ($100).
	AnthropicTotalCapPico = 100_000_000_000_000
)

// ErrFundingMismatch: a ledger path, total or source differs from the funding recorded in the
// allocation or scope identity.
var ErrFundingMismatch = errors.New("rundb: funding does not match the recorded funding")

// Funding says which ledger pays for a stage. The zero value, and source g3-openai, are the
// legacy behaviour: the aggregate G3 ledger of the caller.
type Funding struct {
	Source       string
	LedgerPath   string
	TotalCapPico int64
}

// ResolvedFunding is the normalised funding: one source, one absolute ledger path, one total.
type ResolvedFunding struct {
	Source       string `json:"source"`
	LedgerPath   string `json:"ledger_path"`
	TotalCapPico int64  `json:"total_cap_pico"`
}

// IsAnthropic reports whether the funding is the Anthropic ledger.
func (r ResolvedFunding) IsAnthropic() bool { return r.Source == FundingAnthropic }

// Resolve is a red-phase stub: every source behaves as the legacy G3 funding.
func (f Funding) Resolve() (ResolvedFunding, error) {
	total := f.TotalCapPico
	if total == 0 {
		total = G3TotalCapPico
	}
	return ResolvedFunding{Source: FundingG3OpenAI, LedgerPath: f.LedgerPath, TotalCapPico: total}, nil
}

// StageExposure is the exposure of one stage with its funding, for attribution.
type StageExposure struct {
	Scope   string
	Billing Billing
	Funding ResolvedFunding
	Exposure
}

// Attribution says how much each funding source pays for the stages of one G3 run.
type Attribution struct {
	TotalAttributedPico   int64               `json:"total_attributed_pico"`
	ChargedToG3BudgetPico int64               `json:"charged_to_g3_budget_pico"`
	ByFunding             map[string]Exposure `json:"by_funding"`
	Unpriced              []string            `json:"unpriced_scopes,omitempty"`
}

// Attribute is a red-phase stub.
func Attribute(stages []StageExposure) (Attribution, error) { return Attribution{}, nil }
