package pricetable

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// D1 (slice B arithmetic): the hard per-call reserve is the pinned context cap as the prompt
// bound plus MaxOutputTokens, at the dearest reachable tier and bucket. Pico per MTok: 1 USD = 1e12.

func TestPinnedRates(t *testing.T) {
	s, ok := AnthropicPricing("claude-sonnet-5-5")
	if !ok || s.ContextCapTokens != 1_000_000 || len(s.Tiers) != 1 || s.Tiers[0].UpToPromptTokens != nil {
		t.Fatalf("sonnet: %+v %v", s, ok)
	}
	if got := s.Tiers[0]; got.Input != 2e12 || got.Output != 10e12 || got.CacheRead != 1e11 || got.CacheWrite5m != 2.5e12 || got.CacheWrite1h != 4e12 {
		t.Fatalf("sonnet rates: %+v", got)
	}
	h, ok := AnthropicPricing("claude-haiku-5-5")
	if !ok || h.ContextCapTokens != 1_000_000 || len(h.Tiers) != 2 || h.Tiers[0].UpToPromptTokens == nil || *h.Tiers[0].UpToPromptTokens != 100000 || h.Tiers[1].UpToPromptTokens != nil {
		t.Fatalf("haiku: %+v %v", h, ok)
	}
	lo, hi := h.Tiers[0], h.Tiers[1]
	if lo.Input != 1e11 || lo.Output != 5e11 || lo.CacheRead != 1e10 || lo.CacheWrite5m != 1.25e11 || lo.CacheWrite1h != 2e11 {
		t.Fatalf("haiku low: %+v", lo)
	}
	if hi.Input != 5e11 || hi.Output != 2.5e12 || hi.CacheRead != 5e10 || hi.CacheWrite5m != 6.25e11 || hi.CacheWrite1h != 1e12 {
		t.Fatalf("haiku high: %+v", hi)
	}
	for _, m := range []string{"", "claude-opus-5-5", "claude-haiku-5-5 ", "CLAUDE-HAIKU-5-5"} {
		if _, ok := AnthropicPricing(m); ok {
			t.Errorf("%q must not be priced", m)
		}
	}
}

func TestAnthropicPricingIsACopy(t *testing.T) {
	a, ok := AnthropicPricing("claude-haiku-5-5")
	if !ok || len(a.Tiers) == 0 || a.Tiers[0].UpToPromptTokens == nil {
		t.Fatal("haiku is not priced")
	}
	a.Tiers[0].Input = 1
	*a.Tiers[0].UpToPromptTokens = 1
	b, _ := AnthropicPricing("claude-haiku-5-5")
	if b.Tiers[0].Input != 1e11 || *b.Tiers[0].UpToPromptTokens != 100000 {
		t.Fatal("pinned data was mutated through a returned value")
	}
}

func TestHardReserveHaikuSonnet(t *testing.T) {
	// Haiku: 1M tokens at the high tier's dearest bucket (1h write, $1/MTok) = $1.00, plus 4096 out at $2.50/MTok.
	got, err := HardReservePico("claude-haiku-5-5", 4096)
	if want := int64(1_000_000*1e12/1e6 + 4096*2.5e12/1e6); err != nil || got != want {
		t.Fatalf("haiku %d %v want %d", got, err, want)
	}
	// Sonnet: 1M tokens at $4/MTok (1h write) = $4.00, plus 4096 out at $10/MTok.
	got, err = HardReservePico("claude-sonnet-5-5", 4096)
	if want := int64(1_000_000*4e12/1e6 + 4096*10e12/1e6); err != nil || got != want {
		t.Fatalf("sonnet %d %v want %d", got, err, want)
	}
}

func TestHardReserveRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		model string
		out   int64
	}{
		"unknown model": {"claude-opus-5-5", 100},
		"empty model":   {"", 100},
		"zero output":   {"claude-haiku-5-5", 0},
		"negative":      {"claude-haiku-5-5", -1},
		"above cap":     {"claude-haiku-5-5", 1_000_001},
		"above 128k":    {"claude-sonnet-5-5", 128_001},
	} {
		if v, err := HardReservePico(c.model, c.out); !errors.Is(err, model.ErrInvalid) || v != 0 {
			t.Errorf("%s: %d %v", name, v, err)
		}
	}
}

// The reserve is not reduced for a smaller request and grows with MaxOutputTokens only.
func TestHardReserveMonotoneInOutput(t *testing.T) {
	a, _ := HardReservePico("claude-haiku-5-5", 1000)
	b, _ := HardReservePico("claude-haiku-5-5", 1001)
	if b <= a {
		t.Fatalf("%d %d", a, b)
	}
}

func TestWorstReserveInternalNonMonotoneAndOverflow(t *testing.T) {
	// a cheap last tier does not hide the dear first one; rounding is up, once
	up := int64(1000)
	tiers := []canonTier{{UpToPromptTokens: &up, Input: 1e11, Output: 1, CacheRead: 1, CacheWrite5m: 1, CacheWrite1h: 9e12}, {Input: 1, Output: 1, CacheRead: 1, CacheWrite5m: 1, CacheWrite1h: 1}}
	got, ok := worstReservePico(tiers, 5000, 100)
	if want := int64(5000*9e12/1e6 + 1); !ok || got != want { // 100*1/1e6 rounds into the single final round-up
		t.Fatalf("%d %v want %d", got, ok, want)
	}
	if _, ok := worstReservePico([]canonTier{{Input: math.MaxInt64}}, 1<<40, 1); ok {
		t.Fatal("an int64 overflow must be refused, not wrapped")
	}
	// a tier starting above the prompt bound is not reachable
	if got, ok := worstReservePico(tiers, 1000, 0); !ok || got != int64(1000*9e12/1e6) {
		t.Fatalf("boundary: %d %v", got, ok)
	}
}

func anthropicDoc(t *testing.T, modelName string, maxOut int64) (string, runner.Profile) {
	t.Helper()
	p := runner.Profile{Kind: "anthropic", Model: modelName, MaxOutputTokens: int(maxOut), JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}
	e, err := AnthropicEntryJSON(model.RunnerProfileDigest(p), modelName, 196608, maxOut)
	if err != nil {
		t.Fatal(err)
	}
	return doc2(string(e)), p
}

// The generated entry parses (Parse checks declared caps and worst arithmetic), carries the
// reserve, and one pico less is invalid.
func TestAnthropicEntryParsesAtExactWorst(t *testing.T) {
	for _, m := range []string{"claude-haiku-5-5", "claude-sonnet-5-5"} {
		doc, p := anthropicDoc(t, m, 4096)
		tb, err := Parse([]byte(doc))
		if err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		want, _ := HardReservePico(m, 4096)
		if !strings.Contains(doc, `"pico_per_call":`+strconv.FormatInt(want, 10)) {
			t.Fatalf("%s: reserve not in entry: %s", m, doc)
		}
		if !strings.Contains(doc, `"max_prompt_tokens":1000000`) || !strings.Contains(doc, `"source":"`+AnthropicPolicy+`"`) {
			t.Fatalf("%s: caps or provenance missing: %s", m, doc)
		}
		_ = tb
		_ = p
		low := strings.Replace(doc, `"pico_per_call":`+strconv.FormatInt(want, 10), `"pico_per_call":`+strconv.FormatInt(want-1, 10), 1)
		if _, err := Parse([]byte(low)); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s: one pico below the worst case parsed: %v", m, err)
		}
	}
}

// End to end on the generated table: A06 normalization example and the Haiku boundary.
func TestAnthropicEntryPricesTheNormalizationExample(t *testing.T) {
	doc, p := anthropicDoc(t, "claude-sonnet-5-5", 4096)
	tb := mustParse(t, doc)
	u := usageOf(1200, 50, 900, 200, ptr(0))
	if c, ok := tb.Cost(p, u); !ok || c != 1_290_000_000 {
		t.Fatalf("%d %v", c, ok)
	}
	doc, p = anthropicDoc(t, "claude-haiku-5-5", 4096)
	hb := mustParse(t, doc)
	lo, ok1 := hb.Cost(p, usageOf(100000, 10, 0, 0, nil))
	hi, ok2 := hb.Cost(p, usageOf(100001, 10, 0, 0, nil))
	if !ok1 || !ok2 || lo != 100000*1e11/1e6+10*5e11/1e6 || hi != 100001*5e11/1e6+10*2.5e12/1e6 {
		t.Fatalf("%d/%v %d/%v", lo, ok1, hi, ok2)
	}
}

func TestAnthropicEntryRefusals(t *testing.T) {
	for name, f := range map[string]func() ([]byte, error){
		"unknown model": func() ([]byte, error) { return AnthropicEntryJSON("p", "claude-opus-5-5", 1, 1) },
		"zero output":   func() ([]byte, error) { return AnthropicEntryJSON("p", "claude-haiku-5-5", 1, 0) },
		"zero bytes":    func() ([]byte, error) { return AnthropicEntryJSON("p", "claude-haiku-5-5", 0, 1) },
		"empty profile": func() ([]byte, error) { return AnthropicEntryJSON("", "claude-haiku-5-5", 1, 1) },
	} {
		if b, err := f(); !errors.Is(err, model.ErrInvalid) || b != nil {
			t.Errorf("%s: %q %v", name, b, err)
		}
	}
}

// 128000 is the documented per-request output maximum of these models.
func TestHardReserveOutputMax128k(t *testing.T) {
	for _, m := range []string{"claude-haiku-5-5", "claude-sonnet-5-5"} {
		if _, err := HardReservePico(m, 128_000); err != nil {
			t.Errorf("%s at 128000: %v", m, err)
		}
		if _, err := HardReservePico(m, 128_001); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s at 128001: %v", m, err)
		}
	}
}
