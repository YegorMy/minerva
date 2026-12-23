package pricetable

import (
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

// D1: a tiered Anthropic entry admits by output cap only; the context cap is the prompt bound,
// so no byte limit is consulted.

func anthropicProfile(modelName string, maxOut int) runner.Profile {
	return runner.Profile{Kind: "anthropic", Model: modelName, MaxOutputTokens: maxOut, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "anthropic/2"}
}

func reqOut(n int) runner.Request {
	return runner.Request{Limits: runner.Limits{MaxOutputTokens: n}}
}

func TestTieredReserveAdmission(t *testing.T) {
	for _, m := range []string{"claude-haiku-5-5", "claude-sonnet-5-5"} {
		p := anthropicProfile(m, 4096)
		e, err := AnthropicEntryJSON(model.RunnerProfileDigest(p), m, 196608, 4096)
		if err != nil {
			t.Fatal(err)
		}
		tb := mustParse(t, doc2(string(e)))
		want, _ := HardReservePico(m, 4096)
		for _, out := range []int{1, 4096} {
			if got, err := tb.Reserve(p, reqOut(out)); err != nil || got != want {
				t.Errorf("%s out=%d: %d %v want %d", m, out, got, err, want)
			}
		}
		// no byte bound: a huge input limit does not matter, a zero one neither
		for _, in := range []int{0, 1 << 30} {
			r := runner.Request{Limits: runner.Limits{MaxInputBytes: in, MaxOutputTokens: 100}}
			if got, err := tb.Reserve(p, r); err != nil || got != want {
				t.Errorf("%s in=%d: %d %v", m, in, got, err)
			}
		}
		for name, out := range map[string]int{"above applies_when": 4097, "zero": 0, "negative": -1} {
			if _, err := tb.Reserve(p, reqOut(out)); !errors.Is(err, ErrNoReserve) {
				t.Errorf("%s %s: %v", m, name, err)
			}
		}
		other := p
		other.ModelRevision = "r2" // different profile digest: not listed
		if _, err := tb.Reserve(other, reqOut(10)); !errors.Is(err, ErrNoReserve) {
			t.Errorf("%s profile mismatch: %v", m, err)
		}
	}
}

// A tiered entry is admitted only when it is an Anthropic entry for a pinned model whose
// reserve and prompt bound are at least the pinned hard values.
func TestTieredReserveRefusesNonAnthropicOrUnderReserved(t *testing.T) {
	// the generic fake-profile tiered entry of the arithmetic tests is not an Anthropic entry
	if _, err := sonnetTable(t).Reserve(prof, reqOut(100)); !errors.Is(err, ErrNoReserve) {
		t.Fatalf("non-Anthropic tiered entry: %v", err)
	}
	// pinned model name, cheap invented rates and a small reserve: Parse accepts its own
	// arithmetic, but it is not the pinned tariff
	p := anthropicProfile("claude-haiku-5-5", 4096)
	cheap := []tier{{nil, 1, 1, 1, 1, 1}}
	small := tieredEntry(cheap, 1, 200000, 4096)
	small = strings.Replace(small, pid(), model.RunnerProfileDigest(p), 1)
	tb := mustParse(t, doc2(small))
	if _, err := tb.Reserve(p, reqOut(100)); !errors.Is(err, ErrNoReserve) {
		t.Fatalf("under-reserved entry: %v", err)
	}
	// an unpinned model is refused even with a generous reserve
	q := anthropicProfile("claude-opus-5-5", 4096)
	big := strings.Replace(tieredEntry(sonnet, 9_000_000_000_000, 1_000_000, 4096), pid(), model.RunnerProfileDigest(q), 1)
	if _, err := mustParse(t, doc2(big)).Reserve(q, reqOut(100)); !errors.Is(err, ErrNoReserve) {
		t.Fatalf("unpinned model: %v", err)
	}
}
