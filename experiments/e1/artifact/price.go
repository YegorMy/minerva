package artifact

import (
	"strings"

	"aluna/minerva/runner"
)

// PriceSchema is the price table format.
const PriceSchema = "e1-price-table/1"

// LongContext is the tier used when the prompt exceeds ThresholdInputTokens.
type LongContext struct {
	ThresholdInputTokens int64 `json:"threshold_input_tokens"`
	Input                Rate  `json:"input"`
	CachedInput          *Rate `json:"cached_input,omitempty"`
	CacheWrite5m         *Rate `json:"cache_write_5m,omitempty"`
	CacheWrite1h         *Rate `json:"cache_write_1h,omitempty"`
	Output               Rate  `json:"output"`
}

// ModelPrice is the price of one "provider/model" key, USD per 1M tokens.
type ModelPrice struct {
	Tier         string       `json:"tier"`
	Input        Rate         `json:"input"`
	CachedInput  *Rate        `json:"cached_input,omitempty"`
	CacheWrite5m *Rate        `json:"cache_write_5m,omitempty"`
	CacheWrite1h *Rate        `json:"cache_write_1h,omitempty"`
	Output       Rate         `json:"output"`
	LongContext  *LongContext `json:"long_context,omitempty"`
	SourceURL    string       `json:"source_url"`
}

// PriceTable is the e1-price-table/1 file.
type PriceTable struct {
	Schema      string                `json:"schema"`
	RetrievedAt string                `json:"retrieved_at"`
	Currency    string                `json:"currency"`
	Unit        string                `json:"unit"`
	Models      map[string]ModelPrice `json:"models"`
	Notes       []string              `json:"notes"`
}

// ReadPriceTable parses a price table (unknown fields rejected, duplicate keys rejected,
// exponent or >6-decimal prices rejected) and returns it with the sha256 of its bytes.
func ReadPriceTable(raw []byte) (*PriceTable, string, error) {
	var t PriceTable
	if err := DecodeKnown(raw, &t); err != nil {
		return nil, "", err
	}
	if t.Schema != PriceSchema || t.Currency != "USD" || t.Unit != "per_1M_tokens" || len(t.Models) == 0 {
		return nil, "", formatErr("bad price table header")
	}
	for k, m := range t.Models {
		if !strings.Contains(k, "/") || m.Input == 0 && m.Output == 0 {
			return nil, "", formatErr("bad price table model %q", k)
		}
		if lc := m.LongContext; lc != nil && lc.ThresholdInputTokens <= 0 {
			return nil, "", formatErr("bad long_context threshold for %q", k)
		}
	}
	return &t, SHA256Hex(raw), nil
}

// tierRates are the effective rates of one tier.
type tierRates struct {
	name             string
	input, output    Rate
	cached, w5m, w1h *Rate
}

func (m ModelPrice) tier(promptTokens int64) tierRates {
	if lc := m.LongContext; lc != nil && promptTokens > lc.ThresholdInputTokens {
		return tierRates{"long_context", lc.Input, lc.Output, lc.CachedInput, lc.CacheWrite5m, lc.CacheWrite1h}
	}
	return tierRates{"standard", m.Input, m.Output, m.CachedInput, m.CacheWrite5m, m.CacheWrite1h}
}

// WorstCase bounds the cost of one call: inputTokensUpper priced at the highest input-side
// rate of the tier selected by that bound, plus maxOutputTokens at the output rate.
func (t *PriceTable) WorstCase(key string, inputTokensUpper, maxOutputTokens int64) (Money, error) {
	m, ok := t.Models[key]
	if !ok {
		return 0, formatErr("no price for %q", key)
	}
	tr := m.tier(inputTokensUpper)
	in := tr.input
	for _, r := range []*Rate{tr.w5m, tr.w1h} {
		if r != nil && *r > in {
			in = *r
		}
	}
	a, err := in.Cost(inputTokensUpper)
	if err != nil {
		return 0, err
	}
	b, err := tr.output.Cost(maxOutputTokens)
	if err != nil {
		return 0, err
	}
	return a.Add(b)
}

// BillableBuckets are the token buckets that were priced, after provider semantics.
type BillableBuckets struct {
	Tier              string `json:"tier"`
	InputTokens       int64  `json:"input_tokens"`
	CachedInputTokens int64  `json:"cached_input_tokens"`
	CacheWriteTokens  int64  `json:"cache_write_tokens"`
	OutputTokens      int64  `json:"output_tokens"`
}

// CostRecord is the stored cost of one attempt.
type CostRecord struct {
	ProviderReportedUSD *string          `json:"provider_reported_usd"`
	DerivedUSD          *string          `json:"derived_usd"`
	PriceTableSHA256    string           `json:"price_table_sha256"`
	BillableBuckets     *BillableBuckets `json:"billable_buckets"`
	UnknownReason       *string          `json:"unknown_reason"`
}

// Known returns the cost to settle: provider-reported if present, else derived.
func (c CostRecord) Known() (Money, bool) {
	for _, p := range []*string{c.ProviderReportedUSD, c.DerivedUSD} {
		if p != nil {
			if m, err := ParseMoney(*p); err == nil {
				return m, true
			}
		}
	}
	return 0, false
}

func unknownCost(sha, reason string, rep *string) CostRecord {
	return CostRecord{ProviderReportedUSD: rep, PriceTableSHA256: sha, UnknownReason: &reason}
}

// DeriveCost prices a Runner usage. Provider semantics come from the key prefix:
// "openai/": cached input is a subset of input and reasoning a subset of output, so neither
// is added again; "anthropic/": input excludes cache reads and writes, which are priced
// separately. Anything the usage does not report stays unknown: no zero is invented.
func DeriveCost(t *PriceTable, tableSHA, key string, u runner.Usage) CostRecord {
	var reported *string
	if u.Cost.Amount != nil && u.Cost.Source == runner.CostReported && u.Cost.Currency == "USD" {
		if m, err := ParseMoney(*u.Cost.Amount); err == nil {
			s := m.String()
			reported = &s
		}
	}
	m, ok := t.Models[key]
	if !ok {
		return unknownCost(tableSHA, "model_not_in_price_table", reported)
	}
	if u.InputTokens == nil || u.OutputTokens == nil {
		return unknownCost(tableSHA, "input_or_output_tokens_unknown", reported)
	}
	in, out := *u.InputTokens, *u.OutputTokens
	var read, write int64
	if u.CacheReadTokens != nil {
		read = *u.CacheReadTokens
	}
	if u.CacheWriteTokens != nil {
		write = *u.CacheWriteTokens
	}
	var bb BillableBuckets
	var prompt int64
	switch {
	case strings.HasPrefix(key, "openai/"):
		if u.CacheReadTokens == nil {
			return unknownCost(tableSHA, "cache_read_tokens_unknown", reported)
		}
		if write > 0 {
			return unknownCost(tableSHA, "cache_write_semantics_unsupported", reported)
		}
		if read > in {
			return unknownCost(tableSHA, "cached_tokens_exceed_input", reported)
		}
		prompt = in
		bb = BillableBuckets{InputTokens: in - read, CachedInputTokens: read, OutputTokens: out}
	case strings.HasPrefix(key, "anthropic/"):
		if u.CacheReadTokens == nil {
			return unknownCost(tableSHA, "cache_read_tokens_unknown", reported)
		}
		prompt = in + read + write
		bb = BillableBuckets{InputTokens: in, CachedInputTokens: read, CacheWriteTokens: write, OutputTokens: out}
	default:
		return unknownCost(tableSHA, "provider_semantics_unknown", reported)
	}
	tr := m.tier(prompt)
	bb.Tier = tr.name
	var writeRate *Rate
	if write > 0 {
		switch {
		case tr.w5m != nil && tr.w1h == nil:
			writeRate = tr.w5m
		case tr.w1h != nil && tr.w5m == nil:
			writeRate = tr.w1h
		case tr.w5m != nil && *tr.w5m == *tr.w1h:
			writeRate = tr.w5m
		default:
			return unknownCost(tableSHA, "cache_write_rate_missing_or_ambiguous", reported)
		}
	}
	if read > 0 && tr.cached == nil {
		return unknownCost(tableSHA, "cached_input_rate_missing", reported)
	}
	total := Money(0)
	add := func(r *Rate, n int64) error {
		if n == 0 {
			return nil
		}
		c, err := r.Cost(n)
		if err == nil {
			total, err = total.Add(c)
		}
		return err
	}
	in0, out0 := tr.input, tr.output
	zero := Rate(0)
	cached := tr.cached
	if cached == nil {
		cached = &zero
	}
	if writeRate == nil {
		writeRate = &zero
	}
	for _, p := range []struct {
		r *Rate
		n int64
	}{{&in0, bb.InputTokens}, {cached, bb.CachedInputTokens}, {writeRate, bb.CacheWriteTokens}, {&out0, bb.OutputTokens}} {
		if add(p.r, p.n) != nil {
			return unknownCost(tableSHA, "cost_overflow", reported)
		}
	}
	s := total.String()
	return CostRecord{ProviderReportedUSD: reported, DerivedUSD: &s, PriceTableSHA256: tableSHA, BillableBuckets: &bb}
}
