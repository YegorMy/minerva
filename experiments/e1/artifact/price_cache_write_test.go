package artifact

import (
	"testing"

	"aluna/minerva/runner"
)

func TestSolDeltaOpenAICacheWriteTable(t *testing.T) {
	// Same fields and rates as the current price table's gpt-6-luna entry.
	raw := []byte(`{"schema":"e1-price-table/1","retrieved_at":"2026-11-08","currency":"USD","unit":"per_1M_tokens","models":{"openai/gpt-6-luna":{"tier":"standard","input":0.1,"cached_input":0.01,"cache_write":0.125,"output":0.5,"long_context":{"threshold_input_tokens":272000,"input":0.2,"cached_input":0.02,"cache_write":0.25,"output":0.75},"source_url":"https://developers.openai.com/api/docs/pricing","cache_write_source_url":"https://developers.openai.com/api/docs/guides/prompt-caching"}},"notes":[]}`)
	pt, h, err := ReadPriceTable(raw)
	if err != nil {
		t.Fatalf("current cache-write price format rejected: %v", err)
	}
	for _, tc := range []struct {
		input         int64
		reserve, cost string
	}{{100, "0.0000175", "0.0000128"}, {300000, "0.0750075", "0.0600061"}} {
		w, err := pt.WorstCase("openai/gpt-6-luna", tc.input, 10)
		if err != nil || w.String() != tc.reserve {
			t.Errorf("input=%d reserve=%s err=%v, want %s", tc.input, w, err, tc.reserve)
		}
		u := runner.Usage{InputTokens: i64(tc.input), OutputTokens: i64(10), CacheReadTokens: i64(30), CacheWriteTokens: i64(80)}
		// For the small case use 20 write tokens, leaving 50 ordinary tokens.
		if tc.input == 100 {
			u.CacheWriteTokens = i64(20)
		}
		c := DeriveCost(pt, h, "openai/gpt-6-luna", u)
		if c.DerivedUSD == nil || *c.DerivedUSD != tc.cost {
			t.Errorf("input=%d cost=%+v, want %s", tc.input, c, tc.cost)
		}
	}
}

func TestSolDeltaUnknownOpenAICacheWrite(t *testing.T) {
	pt, h := loadTable(t)
	u := runner.Usage{InputTokens: i64(100), OutputTokens: i64(10), CacheReadTokens: i64(0)}
	c := DeriveCost(pt, h, "openai/gpt-6-luna", u)
	if c.DerivedUSD != nil {
		t.Fatalf("unknown cache-write bucket priced as zero: %s", *c.DerivedUSD)
	}
}

// The exact reviewed table (sha 2be01ed1...) parses, including cache_write at both levels.
func TestSolDeltaReviewedTableParsesAndIsPinned(t *testing.T) {
	pt, h := loadTable(t)
	if h != "2be01ed1143749c097d78985107d4881519beef22e27bf8dcbd3abe55e934ac5" {
		t.Fatalf("testdata table is not the reviewed one: %s", h)
	}
	m := pt.Models["openai/gpt-6-luna"]
	if m.CacheWrite == nil || m.LongContext == nil || m.LongContext.CacheWrite == nil || m.WriteSource == "" {
		t.Fatalf("%+v", m)
	}
	u := runner.Usage{InputTokens: i64(100), OutputTokens: i64(10), CacheReadTokens: i64(0), CacheWriteTokens: i64(0)}
	if c := DeriveCost(pt, h, "openai/gpt-6-luna", u); c.DerivedUSD == nil || *c.DerivedUSD != "0.000015" {
		t.Fatalf("explicit zero write must be known: %+v", c)
	}
}
