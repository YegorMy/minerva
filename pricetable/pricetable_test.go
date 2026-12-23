package pricetable

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/morpheus"
	"github.com/YegorMy/minerva/runner"
)

var _ morpheus.PriceSeam = (*Table)(nil)

var prof = runner.Profile{Kind: "fake", Model: "metered-m", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "a1"}

func pid() string { return model.RunnerProfileDigest(prof) }

func ptr(n int64) *int64 { return &n }

func ratesDoc(in, out, cr, cw int64) string {
	return fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":%d,"output":%d,"cache_read":%d,"cache_write":%d},`+
		`"reserve":{"pico_per_call":5000,"applies_when":{"max_input_bytes":2000,"max_output_tokens":1000}}}]}`, pid(), in, out, cr, cw)
}

func reportedDoc() string {
	return fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd",`+
		`"reserve":{"pico_per_call":7000,"applies_when":{"max_input_bytes":2000,"max_output_tokens":1000}}}]}`, pid())
}

func mustParse(t *testing.T, doc string) *Table {
	t.Helper()
	tb, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// 1 pico per input token, 2 per output, 0.1 per cache read, 1.25 per cache write.
func ratesTable(t *testing.T) *Table {
	return mustParse(t, ratesDoc(1_000_000, 2_000_000, 100_000, 1_250_000))
}

func TestCachedTokensAreSubsetsOfInputAndNeverCountedTwice(t *testing.T) {
	// Runner shape (claude.go usageOf): InputTokens = fresh + cache read + cache creation.
	u := runner.Usage{InputTokens: ptr(1000), OutputTokens: ptr(50), CacheReadTokens: ptr(600), CacheWriteTokens: ptr(100)}
	got, ok := ratesTable(t).Cost(prof, u)
	// fresh 300*1 + 600*0.1 + 100*1.25 + 50*2 = 585. Adding the cache buckets on top of the input would give 1285.
	if !ok || got != 585 {
		t.Fatalf("cost %d ok=%v, want 585", got, ok)
	}
}

func TestRoundingIsOneRoundUpOfTheWholeSum(t *testing.T) {
	tb := mustParse(t, ratesDoc(400_000, 400_000, 400_000, 400_000))
	u := runner.Usage{InputTokens: ptr(1), OutputTokens: ptr(1), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}
	// 0.4 + 0.4 = 0.8 pico -> 1, not 1 + 1.
	if got, ok := tb.Cost(prof, u); !ok || got != 1 {
		t.Fatalf("got %d %v", got, ok)
	}
	zero := runner.Usage{InputTokens: ptr(0), OutputTokens: ptr(0), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}
	if got, ok := tb.Cost(prof, zero); !ok || got != 0 {
		t.Fatalf("a measured zero is a real zero: %d %v", got, ok)
	}
}

func TestAbsentUsageNeverBecomesZero(t *testing.T) {
	tb := ratesTable(t)
	full := runner.Usage{InputTokens: ptr(10), OutputTokens: ptr(10), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}
	if _, ok := tb.Cost(prof, full); !ok {
		t.Fatal("control must be known")
	}
	for name, mut := range map[string]func(u *runner.Usage){
		"input":       func(u *runner.Usage) { u.InputTokens = nil },
		"output":      func(u *runner.Usage) { u.OutputTokens = nil },
		"cache read":  func(u *runner.Usage) { u.CacheReadTokens = nil },
		"cache write": func(u *runner.Usage) { u.CacheWriteTokens = nil },
	} {
		u := full
		mut(&u)
		if c, ok := tb.Cost(prof, u); ok {
			t.Fatalf("%s absent must make the cost unknown, got %d", name, c)
		}
	}
	if _, ok := tb.Cost(prof, runner.Usage{}); ok {
		t.Fatal("empty usage must be unknown")
	}
}

func TestAbsentCacheTokensAreIrrelevantWhenTheirRateEqualsInput(t *testing.T) {
	tb := mustParse(t, ratesDoc(1_000_000, 2_000_000, 1_000_000, 1_000_000))
	u := runner.Usage{InputTokens: ptr(10), OutputTokens: ptr(5)}
	if got, ok := tb.Cost(prof, u); !ok || got != 20 {
		t.Fatalf("got %d %v", got, ok)
	}
}

func TestInconsistentCacheSubsetsAreUnknown(t *testing.T) {
	u := runner.Usage{InputTokens: ptr(10), OutputTokens: ptr(5), CacheReadTokens: ptr(8), CacheWriteTokens: ptr(8)}
	if _, ok := ratesTable(t).Cost(prof, u); ok {
		t.Fatal("cache read + write above the input total is inconsistent")
	}
}

func TestOverflowIsUnknownNotWrapped(t *testing.T) {
	tb := mustParse(t, ratesDoc(math.MaxInt64/2, 1, 1, 1))
	u := runner.Usage{InputTokens: ptr(math.MaxInt64 / 2), OutputTokens: ptr(1), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}
	if c, ok := tb.Cost(prof, u); ok {
		t.Fatalf("overflow must be unknown, got %d", c)
	}
}

func TestUnknownProfileIsUnknownCostAndRefusedReserve(t *testing.T) {
	tb := ratesTable(t)
	other := prof
	other.Model = "other"
	if _, ok := tb.Cost(other, runner.Usage{InputTokens: ptr(1), OutputTokens: ptr(1), CacheReadTokens: ptr(0), CacheWriteTokens: ptr(0)}); ok {
		t.Fatal("a profile outside the table has no price")
	}
	if _, err := tb.Reserve(other, runner.Request{Limits: runner.Limits{MaxInputBytes: 10, MaxOutputTokens: 10}}); err == nil {
		t.Fatal("reserve for an unlisted profile must fail (budget_unknown)")
	}
}

func TestReportedUSDModeRoundsUpOnceAndNeedsReportedCost(t *testing.T) {
	tb := mustParse(t, reportedDoc())
	amt := func(s string) runner.Usage {
		return runner.Usage{Cost: runner.Cost{Amount: &s, Currency: "USD", Source: runner.CostReported}}
	}
	for in, want := range map[string]int64{"0.25": 250_000_000_000, "0.000000000001": 1, "0.0000000000015": 2, "0": 0, "1.234567890123": 1_234_567_890_123} {
		if got, ok := tb.Cost(prof, amt(in)); !ok || got != want {
			t.Fatalf("%s -> %d %v, want %d", in, got, ok, want)
		}
	}
	if _, ok := tb.Cost(prof, runner.Usage{Cost: runner.Cost{Source: runner.CostUnknown}}); ok {
		t.Fatal("unknown cost must stay unknown, not 0")
	}
	eur := amt("1")
	eur.Cost.Currency = "EUR"
	if _, ok := tb.Cost(prof, eur); ok {
		t.Fatal("only USD")
	}
	huge := amt("99999999999999999999.5")
	if _, ok := tb.Cost(prof, huge); ok {
		t.Fatal("pico overflow must be unknown")
	}
	// Token counts play no role in this mode.
	withTokens := amt("0.5")
	withTokens.InputTokens = nil
	if got, ok := tb.Cost(prof, withTokens); !ok || got != 500_000_000_000 {
		t.Fatalf("%d %v", got, ok)
	}
}

func TestReserveChecksAppliesWhenAgainstRequestLimits(t *testing.T) {
	tb := ratesTable(t)
	req := func(in, out int) runner.Request {
		return runner.Request{Limits: runner.Limits{MaxInputBytes: in, MaxOutputBytes: 100, MaxOutputTokens: out}}
	}
	if got, err := tb.Reserve(prof, req(2000, 1000)); err != nil || got != 5000 {
		t.Fatalf("within bounds: %d %v", got, err)
	}
	for name, r := range map[string]runner.Request{"input over": req(2001, 10), "output over": req(10, 1001), "no input limit": req(0, 10), "no output limit": req(10, 0)} {
		if got, err := tb.Reserve(prof, r); err == nil {
			t.Fatalf("%s: an unverified reserve must not be declared conservative (got %d)", name, got)
		}
	}
	if got, err := mustParse(t, reportedDoc()).Reserve(prof, req(5, 5)); err != nil || got != 7000 {
		t.Fatalf("reported_usd reserve: %d %v", got, err)
	}
}

func TestPriceTableIDIsCanonical(t *testing.T) {
	a := ratesTable(t).PriceTableID()
	if len(a) != 64 {
		t.Fatalf("id %q", a)
	}
	// Whitespace and key order do not matter; a rate change does.
	reordered := fmt.Sprintf(`{ "entries":[ {"mode":"rates","reserve":{"applies_when":{"max_output_tokens":1000,"max_input_bytes":2000},"pico_per_call":5000},`+
		`"rates":{"cache_write":1250000,"cache_read":100000,"output":2000000,"input":1000000},"runner_profile_id":%q} ],"version":"price-table/1"}`, pid())
	if mustParse(t, reordered).PriceTableID() != a {
		t.Fatal("id must be a function of the canonical content")
	}
	if mustParse(t, ratesDoc(1_000_001, 2_000_000, 100_000, 1_250_000)).PriceTableID() == a {
		t.Fatal("a changed rate must change the id")
	}
	if mustParse(t, reportedDoc()).PriceTableID() == a {
		t.Fatal("mode is part of the id")
	}
}

func TestEntryOrderDoesNotChangeTheID(t *testing.T) {
	p2 := prof
	p2.Model = "second"
	e := func(id string) string {
		return fmt.Sprintf(`{"runner_profile_id":%q,"mode":"reported_usd","reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}`, id)
	}
	a := mustParse(t, `{"version":"price-table/1","entries":[`+e(pid())+`,`+e(model.RunnerProfileDigest(p2))+`]}`)
	b := mustParse(t, `{"version":"price-table/1","entries":[`+e(model.RunnerProfileDigest(p2))+`,`+e(pid())+`]}`)
	if a.PriceTableID() != b.PriceTableID() {
		t.Fatal("entry order must not matter")
	}
}

func TestParseRefusals(t *testing.T) {
	entry := func(extra string) string {
		return fmt.Sprintf(`{"runner_profile_id":%q,"mode":"rates","rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},"reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}%s}`, pid(), extra)
	}
	doc := func(entries string) string { return `{"version":"price-table/1","entries":[` + entries + `]}` }
	many := make([]string, 17)
	for i := range many {
		many[i] = fmt.Sprintf(`{"runner_profile_id":"%064x","mode":"reported_usd","reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}`, i+1)
	}
	cases := map[string]string{
		"empty":             ``,
		"not an object":     `[]`,
		"trailing data":     doc(entry("")) + ` x`,
		"wrong version":     strings.Replace(doc(entry("")), "price-table/1", "price-table/3", 1),
		"no entries":        doc(``),
		"too many entries":  doc(strings.Join(many, ",")),
		"unknown field":     doc(entry(`,"price_table_id":"x"`)),
		"duplicate key":     strings.Replace(doc(entry("")), `"mode":"rates",`, `"mode":"rates","mode":"rates",`, 1),
		"duplicate profile": doc(entry("") + "," + entry("")),
		"bad mode":          strings.Replace(doc(entry("")), `"rates","rates"`, `"rates","rates"`, 1) + "",
		"float rate":        strings.Replace(doc(entry("")), `"input":1`, `"input":1.5`, 1),
		"negative rate":     strings.Replace(doc(entry("")), `"input":1`, `"input":-1`, 1),
		"missing rate":      strings.Replace(doc(entry("")), `"cache_write":1`, `"x":1`, 1),
		"zero reserve":      strings.Replace(doc(entry("")), `"pico_per_call":1`, `"pico_per_call":0`, 1),
		"zero applies_when": strings.Replace(doc(entry("")), `"max_input_bytes":1`, `"max_input_bytes":0`, 1),
		"no reserve":        fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"reported_usd"}]}`, pid()),
		"short profile id":  strings.Replace(doc(entry("")), pid(), "abc", 1),
		"rates in reported": strings.Replace(doc(entry("")), `"mode":"rates"`, `"mode":"reported_usd"`, 1),
		"no rates in rates": fmt.Sprintf(`{"version":"price-table/1","entries":[{"runner_profile_id":%q,"mode":"rates","reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":1,"max_output_tokens":1}}}]}`, pid()),
		"unsupported mode":  strings.Replace(doc(entry("")), `"mode":"rates"`, `"mode":"subscription"`, 1),
		"huge rate":         strings.Replace(doc(entry("")), `"input":1`, `"input":9223372036854775808`, 1),
	}
	cases["bad mode"] = strings.Replace(doc(entry("")), `"mode":"rates"`, `"mode":"free"`, 1)
	for name, d := range cases {
		_, err := Parse([]byte(d))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if _, err := Parse([]byte(doc(entry("")))); err != nil {
		t.Fatalf("control document must parse: %v", err)
	}
}

func TestDecimalUSDToPico(t *testing.T) {
	ok := map[string]int64{"0": 0, "1": 1_000_000_000_000, "1.25": 1_250_000_000_000, "0.000000000001": 1, "12.5": 12_500_000_000_000}
	for in, want := range ok {
		for _, up := range []bool{false, true} {
			if got, err := DecimalUSDToPico(in, up); err != nil || got != want {
				t.Fatalf("%s up=%v: %d %v", in, up, got, err)
			}
		}
	}
	if got, err := DecimalUSDToPico("0.0000000000011", true); err != nil || got != 2 {
		t.Fatalf("round up: %d %v", got, err)
	}
	if _, err := DecimalUSDToPico("0.0000000000011", false); err == nil {
		t.Fatal("more than 12 fractional digits is not representable without rounding")
	}
	for _, bad := range []string{"", "-1", "1e3", "1.", ".5", "abc", "1,5", " 1", "99999999999999999999", "01"} {
		if _, err := DecimalUSDToPico(bad, true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseOutputIsJSONFree(t *testing.T) {
	// The seam must not expose parse input through errors.
	_, err := Parse([]byte(`{"version":"price-table/1","entries":[{"runner_profile_id":"SECRETVALUE"}]}`))
	if err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Fatalf("error must not echo values: %v", err)
	}
	_ = json.Valid
}
