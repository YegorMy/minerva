package pricetable

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/runner"
)

// Pico dollars per million tokens (1 USD/MTok = 1e12).
type tier struct {
	upTo                *int64
	in, out, cr, w5, w1 int64
}

func (t tier) json() string {
	up := "null"
	if t.upTo != nil {
		up = fmt.Sprint(*t.upTo)
	}
	return fmt.Sprintf(`{"up_to_prompt_tokens":%s,"input":%d,"output":%d,"cache_read":%d,"cache_write_5m":%d,"cache_write_1h":%d}`, up, t.in, t.out, t.cr, t.w5, t.w1)
}

var (
	sonnet = []tier{{nil, 2e12, 10e12, 1e11, 2.5e12, 4e12}}
	haiku  = []tier{{ptr(100000), 1e11, 5e11, 1e10, 1.25e11, 2e11}, {nil, 5e11, 2.5e12, 5e10, 6.25e11, 1e12}}
)

const (
	sonnetReserve = 840_960_000_000 // 200000*4e12/1e6 + 4096*10e12/1e6
	haikuReserve  = 210_240_000_000 // 200000*1e12/1e6 + 4096*2.5e12/1e6
)

func tiersJSON(ts []tier) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = t.json()
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func tieredEntry(ts []tier, reserve, maxPrompt, maxOut int64) string {
	return fmt.Sprintf(`{"runner_profile_id":%q,"mode":"rates_tiered","tiers":%s,`+
		`"pricing":{"source":"pricing page","as_of":"2026-11-10","region":"global","mode":"standard-sync"},`+
		`"reserve":{"pico_per_call":%d,"applies_when":{"max_input_bytes":196608,"max_output_tokens":%d,"max_prompt_tokens":%d}}}`, pid(), tiersJSON(ts), reserve, maxOut, maxPrompt)
}

func doc2(entries ...string) string {
	return `{"version":"price-table/2","entries":[` + strings.Join(entries, ",") + `]}`
}

func sonnetTable(t *testing.T) *Table {
	return mustParse(t, doc2(tieredEntry(sonnet, sonnetReserve, 200000, 4096)))
}
func haikuTable(t *testing.T) *Table {
	return mustParse(t, doc2(tieredEntry(haiku, haikuReserve, 200000, 4096)))
}

func usageOf(in, out, cr, cw int64, oneH *int64) runner.Usage {
	return runner.Usage{InputTokens: ptr(in), OutputTokens: ptr(out), CacheReadTokens: ptr(cr), CacheWriteTokens: ptr(cw), CacheWrite1hTokens: oneH}
}

// Golden: price-table/1 identities are exactly what they were before /2 existed.
func TestV1IDUnchangedGolden(t *testing.T) {
	if got := mustParse(t, ratesDoc(1_000_000, 2_000_000, 100_000, 1_250_000)).PriceTableID(); got != "7333deb733967252b9842f3cef58634f446721c8ec496e94013a8388e911fcc1" {
		t.Fatalf("rates /1 id changed: %s", got)
	}
	if got := mustParse(t, reportedDoc()).PriceTableID(); got != "fcda10e2a1ecbee70a8d1e4f93c44ad400d01ad6e88eed4753c7f2cecf74693e" {
		t.Fatalf("reported /1 id changed: %s", got)
	}
}

func TestV2KeepsItsVersionInTheID(t *testing.T) {
	v1 := mustParse(t, ratesDoc(1_000_000, 2_000_000, 100_000, 1_250_000))
	v2 := mustParse(t, strings.Replace(ratesDoc(1_000_000, 2_000_000, 100_000, 1_250_000), "price-table/1", "price-table/2", 1))
	if v1.PriceTableID() == v2.PriceTableID() {
		t.Fatal("a /2 document must not share the id of its /1 twin")
	}
	// /2 reports the same arithmetic for the legacy modes
	u := runner.Usage{InputTokens: ptr(1000), OutputTokens: ptr(50), CacheReadTokens: ptr(600), CacheWriteTokens: ptr(100)}
	a, ok1 := v1.Cost(prof, u)
	b, ok2 := v2.Cost(prof, u)
	if !ok1 || !ok2 || a != b || a != 585 {
		t.Fatalf("%d/%v %d/%v", a, ok1, b, ok2)
	}
}

func TestV1RejectsV2Constructs(t *testing.T) {
	d := strings.Replace(doc2(tieredEntry(sonnet, sonnetReserve, 200000, 4096)), "price-table/2", "price-table/1", 1)
	if _, err := Parse([]byte(d)); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a /1 document with rates_tiered was accepted: %v", err)
	}
	other := strings.Replace(doc2(), "price-table/2", "price-table/3", 1)
	if _, err := Parse([]byte(other)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	// legacy modes in /2 may not carry the tiered extras
	d = strings.Replace(ratesDoc(1, 2, 3, 4), "price-table/1", "price-table/2", 1)
	d = strings.Replace(d, `"max_output_tokens":1000}`, `"max_output_tokens":1000,"max_prompt_tokens":5}`, 1)
	if _, err := Parse([]byte(d)); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("max_prompt_tokens on a flat mode: %v", err)
	}
}

// A06: fresh=100/read=900/write5m=200/output=50 -> total input 1200, Sonnet $0.00129.
func TestNormalizationExample(t *testing.T) {
	got, ok := sonnetTable(t).Cost(prof, usageOf(1200, 50, 900, 200, ptr(0)))
	if !ok || got != 1_290_000_000 {
		t.Fatalf("%d %v, want 1290000000 pico", got, ok)
	}
}

func TestHaikuThresholdMinus1Plus1(t *testing.T) {
	tb := haikuTable(t)
	for _, c := range []struct {
		in   int64
		want int64
	}{{99_999, 9_999_900_000}, {100_000, 10_000_000_000}, {100_001, 50_000_500_000}} {
		got, ok := tb.Cost(prof, usageOf(c.in, 0, 0, 0, nil))
		if !ok || got != c.want {
			t.Errorf("input %d: %d %v want %d", c.in, got, ok, c.want)
		}
	}
}

func TestThresholdIncludesCacheTokens(t *testing.T) {
	// 50000 fresh + 50001 cached = 100001 prompt tokens: the high tier prices the whole request.
	got, ok := haikuTable(t).Cost(prof, usageOf(100_001, 0, 50_001, 0, nil))
	if !ok || got != 27_500_050_000 {
		t.Fatalf("%d %v", got, ok)
	}
	// the same split just under the threshold stays low: 50000 + 50000
	got, ok = haikuTable(t).Cost(prof, usageOf(100_000, 0, 50_000, 0, nil))
	if !ok || got != (50_000*1e11+50_000*1e10)/1e6 {
		t.Fatalf("%d %v", got, ok)
	}
}

func TestWholeRequestTier(t *testing.T) {
	// Above the threshold even the first 100000 tokens are billed at the high rate.
	hi, _ := haikuTable(t).Cost(prof, usageOf(100_001, 0, 0, 0, nil))
	lo, _ := haikuTable(t).Cost(prof, usageOf(100_000, 0, 0, 0, nil))
	if hi < 5*lo {
		t.Fatalf("hi=%d lo=%d: the high rate must apply to every token", hi, lo)
	}
}

func TestTTLSplitOrUnknown(t *testing.T) {
	tb := sonnetTable(t)
	// 200 written, 50 of them 1h: 150*2.5 + 50*4 on top of fresh 100 + read 900 + out 50
	got, ok := tb.Cost(prof, usageOf(1200, 50, 900, 200, ptr(50)))
	if !ok || got != 1_365_000_000 {
		t.Fatalf("%d %v", got, ok)
	}
	// all 1h
	if got, ok = tb.Cost(prof, usageOf(1200, 50, 900, 200, ptr(200))); !ok || got != (100*2e12+900*1e11+200*4e12+50*10e12)/1e6 {
		t.Fatalf("%d %v", got, ok)
	}
	// write without a TTL split and different 5m/1h rates: never flattened
	if _, ok = tb.Cost(prof, usageOf(1200, 50, 900, 200, nil)); ok {
		t.Fatal("TTL split missing but cost was computed")
	}
	// no write at all: the split is irrelevant
	if _, ok = tb.Cost(prof, usageOf(1000, 50, 900, 0, nil)); !ok {
		t.Fatal("no cache write: nil split is fine")
	}
	// inconsistent split
	if _, ok = tb.Cost(prof, usageOf(1200, 50, 900, 200, ptr(201))); ok {
		t.Fatal("1h above total write")
	}
	if _, ok = tb.Cost(prof, usageOf(1200, 50, 900, 200, ptr(-1))); ok {
		t.Fatal("negative 1h")
	}
	// equal 5m/1h rates make a missing split harmless
	same := []tier{{nil, 1e12, 1e12, 1e11, 2e12, 2e12}}
	eqt := mustParse(t, doc2(tieredEntry(same, 1_000_000_000_000, 1000, 100)))
	if _, ok = eqt.Cost(prof, usageOf(100, 10, 0, 40, nil)); !ok {
		t.Fatal("equal write rates")
	}
}

func TestMissingCountsAreUnknown(t *testing.T) {
	tb := sonnetTable(t)
	for name, mut := range map[string]func(*runner.Usage){
		"input":  func(u *runner.Usage) { u.InputTokens = nil },
		"output": func(u *runner.Usage) { u.OutputTokens = nil },
		"read":   func(u *runner.Usage) { u.CacheReadTokens = nil },
		"write":  func(u *runner.Usage) { u.CacheWriteTokens = nil },
		"subset": func(u *runner.Usage) { u.CacheReadTokens = ptr(2000) },
	} {
		u := usageOf(1200, 50, 900, 200, ptr(0))
		mut(&u)
		if _, ok := tb.Cost(prof, u); ok {
			t.Errorf("%s: cost computed from incomplete usage", name)
		}
	}
}

func TestCheckedArithmeticRounding(t *testing.T) {
	flat := []tier{{nil, 400_000, 400_000, 400_000, 400_000, 400_000}}
	tb := mustParse(t, doc2(tieredEntry(flat, 5000, 100, 100)))
	if got, ok := tb.Cost(prof, usageOf(1, 1, 0, 0, nil)); !ok || got != 1 {
		t.Fatalf("0.8 pico must round up once: %d %v", got, ok)
	}
	if got, ok := tb.Cost(prof, usageOf(0, 0, 0, 0, nil)); !ok || got != 0 {
		t.Fatalf("measured zero: %d %v", got, ok)
	}
	if _, ok := sonnetTable(t).Cost(prof, usageOf(math.MaxInt64/2, 1, 0, 0, nil)); ok {
		t.Fatal("overflow must be unknown")
	}
	if _, ok := sonnetTable(t).Cost(prof, usageOf(10, int64(math.MaxInt64/10_000_000_000_000+1), 0, 0, nil)); ok {
		t.Fatal("output overflow must be unknown")
	}
	if _, ok := sonnetTable(t).Cost(prof, usageOf(-1, 1, 0, 0, nil)); ok {
		t.Fatal("negative input")
	}
}

func TestParseWorstReserve(t *testing.T) {
	// exact worst parses, one pico less does not
	mustParse(t, doc2(tieredEntry(haiku, haikuReserve, 200000, 4096)))
	if _, err := Parse([]byte(doc2(tieredEntry(haiku, haikuReserve-1, 200000, 4096)))); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("reserve below worst: %v", err)
	}
	// a reserve sized for the low tier only fails when the high tier is reachable...
	lowOnly := int64(200000)*200_000_000_000/1_000_000 + 4096*500_000_000_000/1_000_000 // promptBound*w1_low + out*out_low
	if _, err := Parse([]byte(doc2(tieredEntry(haiku, lowOnly, 100001, 4096)))); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("tier 1 is reachable at 100001: %v", err)
	}
	// ...and passes when the declared bound keeps every prompt in the low tier
	mustParse(t, doc2(tieredEntry(haiku, 100000*200_000_000_000/1_000_000+4096*500_000_000_000/1_000_000, 100000, 4096)))
}

func TestParseWorstReserveNonMonotone(t *testing.T) {
	// cheap upper tier, expensive 1h write in the lower one: the maximum is over ALL reachable tiers
	weird := []tier{{ptr(1000), 1e11, 1e11, 1e11, 1e11, 9e12}, {nil, 1e11, 1e11, 1e11, 1e11, 1e11}}
	worst := int64(5000)*9_000_000_000_000/1_000_000 + 100*100_000_000_000/1_000_000
	mustParse(t, doc2(tieredEntry(weird, worst, 5000, 100)))
	if _, err := Parse([]byte(doc2(tieredEntry(weird, worst-1, 5000, 100)))); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("the last tier is not the worst: %v", err)
	}
	// a reserve that overflows int64 arithmetic is invalid, not wrapped
	huge := []tier{{nil, math.MaxInt64, 1, 1, 1, 1}}
	if _, err := Parse([]byte(doc2(tieredEntry(huge, 1, 1<<40, 100)))); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("overflowing worst: %v", err)
	}
}

func TestParseTieredErrors(t *testing.T) {
	good := tieredEntry(sonnet, sonnetReserve, 200000, 4096)
	bad := map[string]string{
		"tiers not increasing": tieredEntry([]tier{{ptr(200), 1, 1, 1, 1, 1}, {ptr(100), 1, 1, 1, 1, 1}, {nil, 1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"duplicate tier":       tieredEntry([]tier{{ptr(100), 1, 1, 1, 1, 1}, {ptr(100), 1, 1, 1, 1, 1}, {nil, 1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"null not last":        tieredEntry([]tier{{nil, 1, 1, 1, 1, 1}, {ptr(100), 1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"no open last tier":    tieredEntry([]tier{{ptr(100), 1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"zero threshold":       tieredEntry([]tier{{ptr(0), 1, 1, 1, 1, 1}, {nil, 1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"negative rate":        tieredEntry([]tier{{nil, -1, 1, 1, 1, 1}}, sonnetReserve, 200000, 4096),
		"no tiers":             tieredEntry(nil, sonnetReserve, 200000, 4096),
		"no max_prompt_tokens": strings.Replace(good, `,"max_prompt_tokens":200000`, ``, 1),
		"zero max_prompt":      tieredEntry(sonnet, sonnetReserve, 0, 4096),
		"rates and tiers":      strings.Replace(good, `"mode":"rates_tiered",`, `"mode":"rates_tiered","rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},`, 1),
		"unknown tier field":   strings.Replace(good, `"cache_write_1h":4000000000000}`, `"cache_write_1h":4000000000000,"extra":1}`, 1),
		"missing tier rate":    strings.Replace(good, `"cache_write_1h":4000000000000`, `"cache_write_1h":null`, 1),
		"bad pricing meta":     strings.Replace(good, `"region":"global"`, `"region":"global","extra":"x"`, 1),
		"tiers on flat mode":   strings.Replace(good, `"mode":"rates_tiered"`, `"mode":"rates"`, 1),
	}
	for name, e := range bad {
		if _, err := Parse([]byte(doc2(e))); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "9223372036854775807") {
			t.Errorf("%s: error echoes a value", name)
		}
	}
	if _, err := Parse([]byte(doc2(good))); err != nil {
		t.Fatal(err)
	}
}

// Metered tiered entries are not admitted by the byte-limit reserve: that needs the exact prompt bound (slice B).
func TestTieredReserveNeedsMeteredAdmission(t *testing.T) {
	req := runner.Request{Limits: runner.Limits{MaxInputBytes: 1000, MaxOutputTokens: 1000}}
	if _, err := sonnetTable(t).Reserve(prof, req); !errors.Is(err, ErrNoReserve) {
		t.Fatalf("tiered Reserve must refuse until a verified token bound exists: %v", err)
	}
}
