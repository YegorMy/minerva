// Package pricetable parses and validates price-table/1 and /2 and implements the pinned price
// seam of the Executor (morpheus.PriceSeam) over them. It reads no file and no service.
//
// price-table/2 is a strict superset of /1: every /1 document is also a valid /2 document
// (with its version string) and keeps its own PriceTableID because the canonical form carries
// the original version. /2 adds mode "rates_tiered": prompt-size tiers chosen by the WHOLE
// prompt (InputTokens, cache included) whose rates apply to the entire request, with separate
// 5m and 1h cache-write rates. Parse checks the declared worst-case arithmetic only: the
// reserve must cover max_prompt_tokens at the dearest rate of every reachable tier plus
// max_output_tokens at that tier's output rate. A tiered entry has no byte-limit reserve:
// Reserve refuses it until a verified token bound exists (metered admission, a later slice).
//
// Billing: runner.Usage.Billing, when set, gates every mode. Uncertain or invalid is unknown
// (the reserve stays held); free_proven settles zero, but only on tiered (metered) entries;
// a nil basis is legacy and prices as before.
//
// A table prices a small explicit set of runner profiles (at most 16). Per profile the mode is
//
//   - "reported_usd": the cost the backend reported in runner.Usage.Cost (USD only);
//   - "rates": pico dollars per million tokens for input, output, cache_read and cache_write.
//     cache_read and cache_write tokens are SUBSETS of InputTokens (the runner reports the
//     whole prompt in InputTokens), so
//     cost = ((in-cr-cw)*r_in + cr*r_cr + cw*r_cw + out*r_out) / 1e6
//     in checked int64 arithmetic with ONE round-up to a whole pico at the end. Reasoning
//     tokens are part of the output count and are not priced separately.
//
// A cost that cannot be computed (a required count absent, an inconsistent split, overflow, an
// unlisted profile, no reported cost) is unknown: the caller keeps the reserve held and never
// records $0. The reserve is a fixed pico_per_call that is valid only for requests whose limits
// are within reserve.applies_when; anything else is refused (budget_unknown).
package pricetable

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"sort"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// Version is the document version.
const Version = "price-table/1"

// Version2 is price-table/2, a strict superset of /1 (adds rates_tiered).
const Version2 = "price-table/2"

// ModeRatesTiered prices by prompt-size tiers and 5m/1h cache writes; /2 only.
const ModeRatesTiered = "rates_tiered"

// Modes.
const (
	ModeReportedUSD = "reported_usd"
	ModeRates       = "rates"
)

const (
	maxEntries = 16
	perMtok    = 1_000_000
	picoPerUSD = 1_000_000_000_000
)

type rawRates struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
}

type rawApplies struct {
	MaxInputBytes   *int64 `json:"max_input_bytes"`
	MaxOutputTokens *int64 `json:"max_output_tokens"`
	MaxPromptTokens *int64 `json:"max_prompt_tokens"` // rates_tiered only
}

type rawTier struct {
	UpToPromptTokens *int64 `json:"up_to_prompt_tokens"` // inclusive; null only on the last tier
	Input            *int64 `json:"input"`
	Output           *int64 `json:"output"`
	CacheRead        *int64 `json:"cache_read"`
	CacheWrite5m     *int64 `json:"cache_write_5m"`
	CacheWrite1h     *int64 `json:"cache_write_1h"`
}

type rawPricing struct {
	Source *string `json:"source"`
	AsOf   *string `json:"as_of"`
	Region *string `json:"region"`
	Mode   *string `json:"mode"`
}

type rawReserve struct {
	PicoPerCall *int64      `json:"pico_per_call"`
	AppliesWhen *rawApplies `json:"applies_when"`
}

type rawEntry struct {
	RunnerProfileID string      `json:"runner_profile_id"`
	Mode            string      `json:"mode"`
	Rates           *rawRates   `json:"rates"`
	Tiers           []rawTier   `json:"tiers"`
	Pricing         *rawPricing `json:"pricing"`
	Reserve         *rawReserve `json:"reserve"`
}

type rawFile struct {
	Version string     `json:"version"`
	Entries []rawEntry `json:"entries"`
}

// Canonical forms: fixed field order, no pointers.
type canonRates struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

type canonApplies struct {
	MaxInputBytes   int64 `json:"max_input_bytes"`
	MaxOutputTokens int64 `json:"max_output_tokens"`
	MaxPromptTokens int64 `json:"max_prompt_tokens,omitempty"`
}

type canonTier struct {
	UpToPromptTokens *int64 `json:"up_to_prompt_tokens"`
	Input            int64  `json:"input"`
	Output           int64  `json:"output"`
	CacheRead        int64  `json:"cache_read"`
	CacheWrite5m     int64  `json:"cache_write_5m"`
	CacheWrite1h     int64  `json:"cache_write_1h"`
}

type canonPricing struct {
	Source string `json:"source"`
	AsOf   string `json:"as_of"`
	Region string `json:"region"`
	Mode   string `json:"mode"`
}

type canonReserve struct {
	PicoPerCall int64        `json:"pico_per_call"`
	AppliesWhen canonApplies `json:"applies_when"`
}

type canonEntry struct {
	RunnerProfileID string        `json:"runner_profile_id"`
	Mode            string        `json:"mode"`
	Rates           *canonRates   `json:"rates,omitempty"`
	Tiers           []canonTier   `json:"tiers,omitempty"`
	Pricing         *canonPricing `json:"pricing,omitempty"`
	Reserve         canonReserve  `json:"reserve"`
}

type canonDoc struct {
	Version string       `json:"version"`
	Entries []canonEntry `json:"entries"`
}

// Table is a validated price table.
type Table struct {
	id      string
	entries map[string]canonEntry
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("price table: "+format+": %w", append(a, model.ErrInvalid)...)
}

// Parse validates a price-table/1 or price-table/2 document. Errors name the violated rule, never a value.
func Parse(raw []byte) (*Table, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, invalid("must be one JSON object")
	}
	if runner.ValidateStrictJSON(raw, 16) != nil {
		return nil, invalid("not strict JSON (duplicate member, invalid UTF-8 or trailing data)")
	}
	var d rawFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, invalid("unknown field or wrong value type")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid("trailing data")
	}
	if d.Version != Version && d.Version != Version2 {
		return nil, invalid("version must be %s or %s", Version, Version2)
	}
	if len(d.Entries) == 0 || len(d.Entries) > maxEntries {
		return nil, invalid("entries must hold 1 to %d profiles", maxEntries)
	}
	t := &Table{entries: map[string]canonEntry{}}
	for _, e := range d.Entries {
		ce, err := canonOf(e, d.Version == Version2)
		if err != nil {
			return nil, err
		}
		if _, dup := t.entries[ce.RunnerProfileID]; dup {
			return nil, invalid("duplicate runner_profile_id")
		}
		t.entries[ce.RunnerProfileID] = ce
	}
	ids := make([]string, 0, len(t.entries))
	for id := range t.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	c := canonDoc{Version: d.Version}
	for _, id := range ids {
		c.Entries = append(c.Entries, t.entries[id])
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	t.id = hex.EncodeToString(sum[:])
	return t, nil
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func nonNeg(v *int64) (int64, bool) {
	if v == nil || *v < 0 {
		return 0, false
	}
	return *v, true
}

func canonOf(e rawEntry, v2 bool) (canonEntry, error) {
	if !hex64.MatchString(e.RunnerProfileID) {
		return canonEntry{}, invalid("runner_profile_id must be a sha256")
	}
	out := canonEntry{RunnerProfileID: e.RunnerProfileID, Mode: e.Mode}
	tiered := e.Mode == ModeRatesTiered
	if (e.Tiers != nil || e.Pricing != nil) && !tiered {
		return canonEntry{}, invalid("tiers and pricing belong to rates_tiered mode only")
	}
	if e.Reserve != nil && e.Reserve.AppliesWhen != nil && e.Reserve.AppliesWhen.MaxPromptTokens != nil && !tiered {
		return canonEntry{}, invalid("max_prompt_tokens belongs to rates_tiered mode only")
	}
	switch e.Mode {
	case ModeReportedUSD:
		if e.Rates != nil {
			return canonEntry{}, invalid("rates are not allowed in reported_usd mode")
		}
	case ModeRatesTiered:
		if !v2 {
			return canonEntry{}, invalid("rates_tiered needs price-table/2")
		}
		if e.Rates != nil {
			return canonEntry{}, invalid("rates are not allowed in rates_tiered mode")
		}
		var err error
		if out.Tiers, err = canonTiers(e.Tiers); err != nil {
			return canonEntry{}, err
		}
		if out.Pricing, err = canonPricingOf(e.Pricing); err != nil {
			return canonEntry{}, err
		}
	case ModeRates:
		if e.Rates == nil {
			return canonEntry{}, invalid("rates mode needs rates")
		}
		var r canonRates
		var ok [4]bool
		r.Input, ok[0] = nonNeg(e.Rates.Input)
		r.Output, ok[1] = nonNeg(e.Rates.Output)
		r.CacheRead, ok[2] = nonNeg(e.Rates.CacheRead)
		r.CacheWrite, ok[3] = nonNeg(e.Rates.CacheWrite)
		if !(ok[0] && ok[1] && ok[2] && ok[3]) {
			return canonEntry{}, invalid("rates need input, output, cache_read and cache_write as non-negative integers")
		}
		out.Rates = &r
	default:
		return canonEntry{}, invalid("mode must be reported_usd, rates or rates_tiered")
	}
	if e.Reserve == nil || e.Reserve.AppliesWhen == nil {
		return canonEntry{}, invalid("reserve with pico_per_call and applies_when is required")
	}
	pc, ok1 := nonNeg(e.Reserve.PicoPerCall)
	ib, ok2 := nonNeg(e.Reserve.AppliesWhen.MaxInputBytes)
	ot, ok3 := nonNeg(e.Reserve.AppliesWhen.MaxOutputTokens)
	if !ok1 || !ok2 || !ok3 || pc == 0 || ib == 0 || ot == 0 {
		return canonEntry{}, invalid("reserve values must be positive integers")
	}
	out.Reserve = canonReserve{PicoPerCall: pc, AppliesWhen: canonApplies{MaxInputBytes: ib, MaxOutputTokens: ot}}
	if tiered {
		mp, ok := nonNeg(e.Reserve.AppliesWhen.MaxPromptTokens)
		if !ok || mp == 0 {
			return canonEntry{}, invalid("rates_tiered needs a positive applies_when.max_prompt_tokens")
		}
		out.Reserve.AppliesWhen.MaxPromptTokens = mp
		if !reserveCoversWorst(out.Tiers, mp, ot, pc) {
			return canonEntry{}, invalid("reserve.pico_per_call is below the declared worst case")
		}
	}
	return out, nil
}

const maxTiers = 8

func canonTiers(in []rawTier) ([]canonTier, error) {
	if len(in) == 0 || len(in) > maxTiers {
		return nil, invalid("rates_tiered needs 1 to %d tiers", maxTiers)
	}
	out := make([]canonTier, len(in))
	var prev int64
	for i, t := range in {
		last := i == len(in)-1
		ct := canonTier{}
		var ok [5]bool
		ct.Input, ok[0] = nonNeg(t.Input)
		ct.Output, ok[1] = nonNeg(t.Output)
		ct.CacheRead, ok[2] = nonNeg(t.CacheRead)
		ct.CacheWrite5m, ok[3] = nonNeg(t.CacheWrite5m)
		ct.CacheWrite1h, ok[4] = nonNeg(t.CacheWrite1h)
		if !(ok[0] && ok[1] && ok[2] && ok[3] && ok[4]) {
			return nil, invalid("every tier needs input, output, cache_read, cache_write_5m and cache_write_1h as non-negative integers")
		}
		switch {
		case last && t.UpToPromptTokens != nil:
			return nil, invalid("the last tier must be open-ended (up_to_prompt_tokens null)")
		case !last && t.UpToPromptTokens == nil:
			return nil, invalid("only the last tier may be open-ended")
		case !last:
			if *t.UpToPromptTokens <= prev {
				return nil, invalid("tier thresholds must be positive and strictly increasing")
			}
			prev = *t.UpToPromptTokens
			v := prev
			ct.UpToPromptTokens = &v
		}
		out[i] = ct
	}
	return out, nil
}

func canonPricingOf(p *rawPricing) (*canonPricing, error) {
	if p == nil || p.Source == nil || p.AsOf == nil || p.Region == nil || p.Mode == nil {
		return nil, invalid("rates_tiered needs pricing provenance (source, as_of, region, mode)")
	}
	for _, v := range []string{*p.Source, *p.AsOf, *p.Region, *p.Mode} {
		if v == "" || len(v) > 64 {
			return nil, invalid("pricing provenance values must be 1 to 64 bytes")
		}
	}
	return &canonPricing{Source: *p.Source, AsOf: *p.AsOf, Region: *p.Region, Mode: *p.Mode}, nil
}

// reserveCoversWorst checks, in exact arithmetic, that pico_per_call >= ceil(worst/1e6) where
// worst is the maximum over all tiers reachable at maxPrompt tokens of
// maxPrompt*max(input, cache_read, cache_write_5m, cache_write_1h) + maxOut*output.
// Rates need not be monotone: the maximum is over every reachable tier, not the last one.
func reserveCoversWorst(tiers []canonTier, maxPrompt, maxOut, reserve int64) bool {
	need, ok := worstReservePico(tiers, maxPrompt, maxOut)
	return ok && need <= reserve
}

// worstReservePico is ceil(worst/1e6) in exact arithmetic with one final round-up; ok=false if
// the result does not fit int64 (never wrapped).
func worstReservePico(tiers []canonTier, maxPrompt, maxOut int64) (int64, bool) {
	worst := new(big.Int)
	var lower int64
	for _, t := range tiers {
		if lower >= maxPrompt {
			break // this tier starts above the declared prompt bound
		}
		top := max(t.Input, t.CacheRead, t.CacheWrite5m, t.CacheWrite1h)
		w := new(big.Int).Mul(big.NewInt(maxPrompt), big.NewInt(top))
		w.Add(w, new(big.Int).Mul(big.NewInt(maxOut), big.NewInt(t.Output)))
		if w.Cmp(worst) > 0 {
			worst = w
		}
		if t.UpToPromptTokens != nil {
			lower = *t.UpToPromptTokens
		}
	}
	need := new(big.Int).Add(worst, big.NewInt(perMtok-1))
	need.Quo(need, big.NewInt(perMtok))
	if !need.IsInt64() {
		return 0, false
	}
	return need.Int64(), true
}

// PriceTableID is sha256 of the canonical JSON (sorted entries, fixed field order).
func (t *Table) PriceTableID() string { return t.id }

// ErrNoReserve is returned when no applicable reserve exists; the caller maps it to budget_unknown.
var ErrNoReserve = errors.New("price table: no applicable reserve")

// Reserve returns the fixed reserve of one call when the profile is listed and the request
// limits are within reserve.applies_when; otherwise ErrNoReserve (an unverified reserve is
// not declared conservative).
func (t *Table) Reserve(p runner.Profile, req runner.Request) (int64, error) {
	e, ok := t.entries[model.RunnerProfileDigest(p)]
	if !ok {
		return 0, ErrNoReserve
	}
	if e.Mode == ModeRatesTiered {
		return 0, ErrNoReserve // no verified prompt-token bound exists for a byte limit
	}
	l, a := req.Limits, e.Reserve.AppliesWhen
	if l.MaxInputBytes <= 0 || int64(l.MaxInputBytes) > a.MaxInputBytes || l.MaxOutputTokens <= 0 || int64(l.MaxOutputTokens) > a.MaxOutputTokens {
		return 0, ErrNoReserve
	}
	return e.Reserve.PicoPerCall, nil
}

// Cost prices measured usage; ok=false means unknown.
func (t *Table) Cost(p runner.Profile, u runner.Usage) (int64, bool) {
	e, ok := t.entries[model.RunnerProfileDigest(p)]
	if !ok {
		return 0, false
	}
	if b := u.Billing; b != nil {
		if b.Validate() != nil {
			return 0, false // an invalid basis is never read as legacy
		}
		switch b.Certainty {
		case runner.BillingUncertain:
			return 0, false
		case runner.BillingFreeProven:
			if e.Mode != ModeRatesTiered {
				return 0, false // older entries make no new billing claims
			}
			if b.Evidence == runner.EvidenceNoRequest {
				return 0, true // proven that nothing was sent: no counters needed
			}
			if _, ok := tieredCost(e.Tiers, u); !ok {
				return 0, false
			}
			return 0, true
		}
	}
	if e.Mode == ModeRatesTiered {
		return tieredCost(e.Tiers, u)
	}
	if e.Mode == ModeReportedUSD {
		if u.Cost.Source != runner.CostReported || u.Cost.Currency != "USD" || u.Cost.Amount == nil {
			return 0, false
		}
		pico, err := DecimalUSDToPico(*u.Cost.Amount, true)
		return pico, err == nil
	}
	return ratesCost(*e.Rates, u)
}

func mulAdd(acc, n, rate int64) (int64, bool) {
	if n < 0 || rate < 0 {
		return 0, false
	}
	if n != 0 && rate > math.MaxInt64/n {
		return 0, false
	}
	m := n * rate
	if acc > math.MaxInt64-m {
		return 0, false
	}
	return acc + m, true
}

func ratesCost(r canonRates, u runner.Usage) (int64, bool) {
	if u.InputTokens == nil || u.OutputTokens == nil {
		return 0, false
	}
	in, out := *u.InputTokens, *u.OutputTokens
	// An absent cache count only matters when its rate differs from the input rate.
	var cr, cw int64
	if u.CacheReadTokens != nil {
		cr = *u.CacheReadTokens
	} else if r.CacheRead != r.Input {
		return 0, false
	}
	if u.CacheWriteTokens != nil {
		cw = *u.CacheWriteTokens
	} else if r.CacheWrite != r.Input {
		return 0, false
	}
	if in < 0 || out < 0 || cr < 0 || cw < 0 || cr > in || cw > in-cr {
		return 0, false
	}
	fresh := in - cr - cw
	var total int64
	var ok bool
	for _, term := range [][2]int64{{fresh, r.Input}, {cr, r.CacheRead}, {cw, r.CacheWrite}, {out, r.Output}} {
		if total, ok = mulAdd(total, term[0], term[1]); !ok {
			return 0, false
		}
	}
	pico := total / perMtok
	if total%perMtok != 0 {
		pico++
	}
	return pico, true
}

// tieredCost prices u at the tier chosen by the whole prompt (InputTokens, cache included);
// that tier's rates apply to every token of the request.
func tieredCost(tiers []canonTier, u runner.Usage) (int64, bool) {
	if u.InputTokens == nil || u.OutputTokens == nil {
		return 0, false
	}
	in, out := *u.InputTokens, *u.OutputTokens
	if in < 0 || out < 0 {
		return 0, false
	}
	var r canonTier
	for _, t := range tiers {
		if t.UpToPromptTokens == nil || in <= *t.UpToPromptTokens {
			r = t
			break
		}
	}
	var cr, cw, w1h int64
	if u.CacheReadTokens != nil {
		cr = *u.CacheReadTokens
	} else if r.CacheRead != r.Input {
		return 0, false
	}
	if u.CacheWriteTokens != nil {
		cw = *u.CacheWriteTokens
	} else if r.CacheWrite5m != r.Input || r.CacheWrite1h != r.Input {
		return 0, false
	}
	if cr < 0 || cw < 0 || cr > in || cw > in-cr {
		return 0, false
	}
	switch {
	case u.CacheWrite1hTokens != nil:
		w1h = *u.CacheWrite1hTokens
		if w1h < 0 || w1h > cw {
			return 0, false
		}
	case cw > 0 && r.CacheWrite5m != r.CacheWrite1h:
		return 0, false // never flatten the TTL
	}
	fresh := in - cr - cw
	var total int64
	var ok bool
	for _, term := range [][2]int64{{fresh, r.Input}, {cr, r.CacheRead}, {cw - w1h, r.CacheWrite5m}, {w1h, r.CacheWrite1h}, {out, r.Output}} {
		if total, ok = mulAdd(total, term[0], term[1]); !ok {
			return 0, false
		}
	}
	pico := total / perMtok
	if total%perMtok != 0 {
		pico++
	}
	return pico, true
}

var decimalRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,29})(\.[0-9]{1,18})?$`)

// DecimalUSDToPico converts a non-negative decimal USD string (at most 30 integer and 18
// fractional digits) to pico dollars. Digits beyond the 12th fractional digit are rounded up
// when roundUp is set and are an error otherwise (zeros there are fine).
func DecimalUSDToPico(s string, roundUp bool) (int64, error) {
	m := decimalRE.FindStringSubmatch(s)
	if m == nil {
		return 0, invalid("not a plain decimal amount")
	}
	whole, frac := m[1], ""
	if len(m[2]) > 1 {
		frac = m[2][1:]
	}
	for len(frac) < 12 {
		frac += "0"
	}
	head, tail := frac[:12], frac[12:]
	n, _ := new(big.Int).SetString(whole+head, 10) // whole*1e12 + head
	if tail != "" {
		if t, _ := new(big.Int).SetString(tail, 10); t.Sign() != 0 {
			if !roundUp {
				return 0, invalid("more than 12 fractional digits")
			}
			n.Add(n, big.NewInt(1))
		}
	}
	if !n.IsInt64() {
		return 0, invalid("amount too large")
	}
	return n.Int64(), nil
}
