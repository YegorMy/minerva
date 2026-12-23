package pricetable

// Pinned Anthropic pricing data and the hard per-call reserve (RFC-014 anthropic backend,
// decision D1).
//
// Rates are standard, global, synchronous USD per million tokens as of 2026-11-10 (pico dollars
// per MTok here: 1 USD = 1e12). Pricing page: platform.claude.com/docs/en/about-claude/pricing.
// Re-check before any live freeze.
//
// The hard reserve of one call is the documented context cap of the pinned model (1M tokens for
// Haiku 5.5 and Sonnet 5.5; platform.claude.com/docs/en/build-with-claude/context-windows) as the
// prompt bound, plus the configured MaxOutputTokens, at the dearest rate of every tier reachable
// at that bound and of every bucket (input, cache read, 5m write, 1h write). The bound is
// intentionally generous (the cap also covers output); the actual cost settles after the
// response and the surplus is released. No token counting is involved.

import (
	"encoding/json"
	"fmt"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// AnthropicPolicy names the pinned pricing provenance.
const AnthropicPolicy = "anthropic-pricing/2026-11-10"

// Tier is one prompt-size tier in pico dollars per million tokens.
type Tier struct {
	UpToPromptTokens                                     *int64 // inclusive; nil only for the last tier
	Input, Output, CacheRead, CacheWrite5m, CacheWrite1h int64
}

// ModelPricing is the pinned tariff and documented context cap of one model.
type ModelPricing struct {
	Model            string
	ContextCapTokens int64
	Tiers            []Tier
}

const contextCap1M = 1_000_000

// maxOutputTokensCap is the documented per-request output maximum of these models
// (platform.claude.com/docs/en/build-with-claude/context-windows).
const maxOutputTokensCap = 128_000

// Tiers use the same whole-request rule as rates_tiered: the tier is chosen by the total prompt
// (cache included) and its rates apply to the entire request.
var anthropicPinned = map[string]ModelPricing{
	"claude-sonnet-5-5": {Model: "claude-sonnet-5-5", ContextCapTokens: contextCap1M, Tiers: []Tier{
		{Input: 2e12, Output: 10e12, CacheRead: 1e11, CacheWrite5m: 2.5e12, CacheWrite1h: 4e12},
	}},
	"claude-haiku-5-5": {Model: "claude-haiku-5-5", ContextCapTokens: contextCap1M, Tiers: []Tier{
		{UpToPromptTokens: new(int64(100000)), Input: 1e11, Output: 5e11, CacheRead: 1e10, CacheWrite5m: 1.25e11, CacheWrite1h: 2e11},
		{Input: 5e11, Output: 2.5e12, CacheRead: 5e10, CacheWrite5m: 6.25e11, CacheWrite1h: 1e12},
	}},
}

// AnthropicPricing returns a copy of the pinned tariff of a supported model.
func AnthropicPricing(model string) (ModelPricing, bool) {
	p, ok := anthropicPinned[model]
	if !ok {
		return ModelPricing{}, false
	}
	out := p
	out.Tiers = make([]Tier, len(p.Tiers))
	for i, t := range p.Tiers {
		if t.UpToPromptTokens != nil {
			v := *t.UpToPromptTokens
			t.UpToPromptTokens = &v
		}
		out.Tiers[i] = t
	}
	return out, true
}

func (p ModelPricing) canon() []canonTier {
	out := make([]canonTier, len(p.Tiers))
	for i, t := range p.Tiers {
		out[i] = canonTier(t)
	}
	return out
}

// HardReservePico is the per-call reserve for model with the configured maxOutputTokens
// (1 <= maxOutputTokens <= 128000); errors wrap model.ErrInvalid and echo no value.
func HardReservePico(modelName string, maxOutputTokens int64) (int64, error) {
	p, ok := AnthropicPricing(modelName)
	if !ok {
		return 0, fmt.Errorf("price table: model has no pinned Anthropic pricing: %w", model.ErrInvalid)
	}
	if maxOutputTokens <= 0 || maxOutputTokens > min(p.ContextCapTokens, maxOutputTokensCap) {
		return 0, fmt.Errorf("price table: max output tokens out of range: %w", model.ErrInvalid)
	}
	r, ok := worstReservePico(p.canon(), p.ContextCapTokens, maxOutputTokens)
	if !ok {
		return 0, fmt.Errorf("price table: reserve overflows: %w", model.ErrInvalid)
	}
	return r, nil
}

// AnthropicEntryJSON renders one price-table/2 entry for a runner profile id. Its reserve is
// HardReservePico and its applies_when carries the context cap as max_prompt_tokens, so Parse
// accepts it at exactly the worst case.
func AnthropicEntryJSON(profileID, modelName string, maxInputBytes, maxOutputTokens int64) ([]byte, error) {
	if profileID == "" || maxInputBytes <= 0 {
		return nil, fmt.Errorf("price table: profile id and input byte cap are required: %w", model.ErrInvalid)
	}
	reserve, err := HardReservePico(modelName, maxOutputTokens)
	if err != nil {
		return nil, err
	}
	p, _ := AnthropicPricing(modelName)
	type applies struct {
		MaxInputBytes   int64 `json:"max_input_bytes"`
		MaxOutputTokens int64 `json:"max_output_tokens"`
		MaxPromptTokens int64 `json:"max_prompt_tokens"`
	}
	entry := struct {
		RunnerProfileID string       `json:"runner_profile_id"`
		Mode            string       `json:"mode"`
		Tiers           []canonTier  `json:"tiers"`
		Pricing         canonPricing `json:"pricing"`
		Reserve         struct {
			PicoPerCall int64   `json:"pico_per_call"`
			AppliesWhen applies `json:"applies_when"`
		} `json:"reserve"`
	}{RunnerProfileID: profileID, Mode: ModeRatesTiered, Tiers: p.canon(),
		Pricing: canonPricing{Source: AnthropicPolicy, AsOf: "2026-11-10", Region: "global", Mode: "standard-sync"}}
	entry.Reserve.PicoPerCall = reserve
	entry.Reserve.AppliesWhen = applies{MaxInputBytes: maxInputBytes, MaxOutputTokens: maxOutputTokens, MaxPromptTokens: p.ContextCapTokens}
	return json.Marshal(entry)
}

// anthropicTieredReserve admits a call of a tiered entry that is an Anthropic entry of a pinned
// model: the entry's reserve and prompt bound must be at least the pinned hard values, and the
// request's output cap must be within applies_when. No byte bound is consulted: the context cap
// is the prompt bound, and an input above it is a provider rejection that keeps its reserve.
func anthropicTieredReserve(p runner.Profile, req runner.Request, e canonEntry) (int64, error) {
	pin, ok := AnthropicPricing(p.Model)
	out := int64(req.Limits.MaxOutputTokens)
	a := e.Reserve.AppliesWhen
	if p.Kind != "anthropic" || !ok || out <= 0 || out > a.MaxOutputTokens || a.MaxPromptTokens < pin.ContextCapTokens {
		return 0, ErrNoReserve
	}
	need, err := HardReservePico(p.Model, out)
	if err != nil || e.Reserve.PicoPerCall < need {
		return 0, ErrNoReserve
	}
	return e.Reserve.PicoPerCall, nil
}

// AnthropicReserve is the hard reserve of one call of an Anthropic profile. Unlike the generic
// Reserve it accepts only a rates_tiered entry whose tiers are exactly the pinned tariff of the
// model, and then applies the pinned floor (pico_per_call >= HardReservePico for the request's
// output cap). A flat rates entry, whatever the table version, is never an Anthropic reserve.
func (t *Table) AnthropicReserve(p runner.Profile, req runner.Request) (int64, error) {
	e, ok := t.entries[model.RunnerProfileDigest(p)]
	pin, pinned := AnthropicPricing(p.Model)
	if !ok || !pinned || e.Mode != ModeRatesTiered || len(e.Tiers) != len(pin.Tiers) {
		return 0, ErrNoReserve
	}
	for i, ct := range pin.canon() {
		a := e.Tiers[i]
		same := a.Input == ct.Input && a.Output == ct.Output && a.CacheRead == ct.CacheRead && a.CacheWrite5m == ct.CacheWrite5m && a.CacheWrite1h == ct.CacheWrite1h &&
			(a.UpToPromptTokens == nil) == (ct.UpToPromptTokens == nil) && (a.UpToPromptTokens == nil || *a.UpToPromptTokens == *ct.UpToPromptTokens)
		if !same {
			return 0, ErrNoReserve
		}
	}
	return anthropicTieredReserve(p, req, e)
}
