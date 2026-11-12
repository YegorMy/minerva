package rundb

import (
	"errors"
	"path/filepath"
	"sort"
)

// Funding sources.
const (
	FundingG3OpenAI  = "g3-openai"
	FundingAnthropic = "anthropic"
	FundingLMEOpenAI = "lme-openai"
	FundingBigMemory = "big-memory"

	// G3TotalCapPico is the default G3 aggregate budget ($40).
	G3TotalCapPico = 40_000_000_000_000
	// AnthropicTotalCapPico is the separate Anthropic API credit ($100).
	AnthropicTotalCapPico = 100_000_000_000_000
	// BigMemoryTotalCapPico is the separate OpenAI big-memory import budget ($100).
	BigMemoryTotalCapPico = 100_000_000_000_000
)

// ErrFundingMismatch: a ledger path, total or source differs from the funding recorded in the
// allocation or scope identity.
var ErrFundingMismatch = errors.New("rundb: funding does not match the recorded funding")

// Funding says which ledger pays for a stage. The zero value, and source g3-openai, are the
// legacy behaviour: the aggregate G3 ledger of the caller, whose path is not part of any
// identity. Source anthropic is the separate $100 ledger, whose path and total are.
type Funding struct {
	Source       string
	LedgerPath   string
	TotalCapPico int64
}

// ResolvedFunding is the normalised funding: one source, one ledger path, one total.
type ResolvedFunding struct {
	Source       string `json:"source"`
	LedgerPath   string `json:"ledger_path"`
	TotalCapPico int64  `json:"total_cap_pico"`
}

// IsAnthropic reports whether the funding is the Anthropic ledger.
func (r ResolvedFunding) IsAnthropic() bool { return r.Source == FundingAnthropic }

// IsLedgerBound distinguishes explicit ledger identities from legacy G3 funding.
func (r ResolvedFunding) IsLedgerBound() bool {
	return r.IsAnthropic() || r.Source == FundingLMEOpenAI || r.Source == FundingBigMemory
}

// Resolve normalises f once. "" and g3-openai are the legacy source (path as given, total
// defaults to $40); ledger-bound sources need an absolute clean path. Anthropic has a
// fixed $100 total; LME uses the explicitly approved remainder after its closed E1 history.
func (f Funding) Resolve() (ResolvedFunding, error) {
	switch f.Source {
	case "", FundingG3OpenAI:
		total := f.TotalCapPico
		if total < 0 {
			return ResolvedFunding{}, errors.New("rundb: funding total is negative")
		}
		if total == 0 {
			total = G3TotalCapPico
		}
		return ResolvedFunding{Source: FundingG3OpenAI, LedgerPath: f.LedgerPath, TotalCapPico: total}, nil
	case FundingAnthropic, FundingLMEOpenAI, FundingBigMemory:
		if f.LedgerPath == "" || !filepath.IsAbs(f.LedgerPath) || filepath.Clean(f.LedgerPath) != f.LedgerPath {
			return ResolvedFunding{}, errors.New("rundb: the funding ledger path must be absolute and clean")
		}
		if f.Source == FundingBigMemory {
			if f.TotalCapPico != BigMemoryTotalCapPico {
				return ResolvedFunding{}, ErrFundingMismatch
			}
			return ResolvedFunding{Source: f.Source, LedgerPath: f.LedgerPath, TotalCapPico: f.TotalCapPico}, nil
		}
		if f.Source == FundingLMEOpenAI {
			if f.TotalCapPico <= 0 || f.TotalCapPico > AnthropicTotalCapPico {
				return ResolvedFunding{}, ErrFundingMismatch
			}
			return ResolvedFunding{Source: f.Source, LedgerPath: f.LedgerPath, TotalCapPico: f.TotalCapPico}, nil
		}
		if f.TotalCapPico != 0 && f.TotalCapPico != AnthropicTotalCapPico {
			return ResolvedFunding{}, ErrFundingMismatch
		}
		return ResolvedFunding{Source: FundingAnthropic, LedgerPath: f.LedgerPath, TotalCapPico: AnthropicTotalCapPico}, nil
	}
	return ResolvedFunding{}, errors.New("rundb: unknown funding source")
}

// StageExposure is the exposure of one stage with its funding, for attribution.
type StageExposure struct {
	Scope   string
	Billing Billing
	Funding ResolvedFunding
	Exposure
}

// Attribution says how much each funding source pays for the stages of one G3 run. A metered
// stage is attributed to G3 in full; only the g3-openai part is charged to the G3 budget, the
// anthropic part is a separate line paid from the Anthropic credit. Subscription and local
// stages have no dollar amount: they are listed as unpriced, never as zero.
type Attribution struct {
	TotalAttributedPico   int64               `json:"total_attributed_pico"`
	ChargedToG3BudgetPico int64               `json:"charged_to_g3_budget_pico"`
	ByFunding             map[string]Exposure `json:"by_funding"`
	Unpriced              []string            `json:"unpriced_scopes,omitempty"`
}

// Attribute sums metered stage exposures by funding source (checked arithmetic).
func Attribute(stages []StageExposure) (Attribution, error) {
	at := Attribution{ByFunding: map[string]Exposure{}}
	for _, s := range stages {
		if s.Billing != BillingMetered {
			at.Unpriced = append(at.Unpriced, s.Scope)
			continue
		}
		src := s.Funding.Source
		if src == "" {
			src = FundingG3OpenAI
		}
		if src != FundingG3OpenAI && src != FundingAnthropic && src != FundingLMEOpenAI && src != FundingBigMemory {
			return Attribution{}, errors.New("rundb: unknown funding source")
		}
		e := at.ByFunding[src]
		var ok [3]bool
		e.SettledPico, ok[0] = addPico(e.SettledPico, s.SettledPico)
		e.UnknownReservePico, ok[1] = addPico(e.UnknownReservePico, s.UnknownReservePico)
		e.OpenReservePico, ok[2] = addPico(e.OpenReservePico, s.OpenReservePico)
		t, ok4 := addPico(at.TotalAttributedPico, s.Total())
		if !ok[0] || !ok[1] || !ok[2] || !ok4 {
			return Attribution{}, errors.New("rundb: attribution overflows")
		}
		at.ByFunding[src], at.TotalAttributedPico = e, t
		if src == FundingG3OpenAI {
			at.ChargedToG3BudgetPico = at.ByFunding[src].Total()
		}
	}
	sort.Strings(at.Unpriced)
	return at, nil
}
