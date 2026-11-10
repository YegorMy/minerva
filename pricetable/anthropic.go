package pricetable

// Pinned Anthropic pricing data and the hard per-call reserve (RFC-014 anthropic backend,
// decision D1). Stub: behaviour arrives in the implementation commit.

import "errors"

// AnthropicPolicy names the pinned pricing provenance (standard, global, synchronous USD/MTok).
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

var errNotImplemented = errors.New("pricetable: not implemented")

// AnthropicPricing returns the pinned tariff of a supported model.
func AnthropicPricing(model string) (ModelPricing, bool) { return ModelPricing{}, false }

// HardReservePico is the per-call reserve: the model's context cap as the prompt bound plus
// maxOutputTokens, at the dearest rate of every reachable tier and bucket, rounded up.
func HardReservePico(model string, maxOutputTokens int64) (int64, error) {
	return 0, errNotImplemented
}

// AnthropicEntryJSON renders one price-table/2 entry for a runner profile id whose reserve is
// HardReservePico, ready to be embedded in a price-table/2 document.
func AnthropicEntryJSON(profileID, model string, maxInputBytes, maxOutputTokens int64) ([]byte, error) {
	return nil, errNotImplemented
}

// worstReservePico is the exact-arithmetic worst case over every reachable tier (stub).
func worstReservePico(tiers []canonTier, maxPrompt, maxOut int64) (int64, bool) { return 0, false }
