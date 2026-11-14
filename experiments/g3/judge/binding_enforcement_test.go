package judge_test

import (
	"context"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/runner"
)

// R1/R2 (Sol review): kind, pricing and funding agree at the library boundary, and only a tiered
// entry at the pinned tariff and floor is an Anthropic reserve.

func TestBackendKindPricingAndFundingMustAgree(t *testing.T) {
	p := haikuProfile()
	table := priceTable(t, p)
	w := apiWorld(t, 1, haikuSettings)
	bare, bps := w.build(t)
	priced, pps := pricedPlan(t, w, p, table)
	api, cli := newAPIJudge(p), newFakeJudge()
	apiO := apiOpts(t, haikuSettings, anthropicFunding(t), 10*usd, table)
	cliO := opts(t)
	cliO.ProfileBytes = []byte(haikuSettings)
	cases := map[string]struct {
		plan judge.JudgePlan
		ps   []judge.BlindPacket
		b    runner.Backend
		o    judge.RunOptions
	}{
		"anthropic backend, bare plan, legacy options": {bare, bps, api, cliO},
		"anthropic backend, bare plan, funded options": {bare, bps, api, apiO},
		"cli backend, priced plan, funded options":     {priced, pps, cli, apiO},
		"anthropic backend, priced plan, no funding":   {priced, pps, api, cliO},
	}
	for name, c := range cases {
		if err := judge.Validate(c.plan, c.b, c.o); err == nil {
			t.Errorf("%s: Validate accepted", name)
		}
		dir := t.TempDir()
		if err := judge.Register(dir, c.b, c.plan, c.ps, w.sel, c.o); err == nil {
			t.Errorf("%s: Register accepted", name)
		}
		if _, err := judge.Run(context.Background(), dir, c.b, c.plan, c.ps, w.sel, c.o); err == nil {
			t.Errorf("%s: Run accepted", name)
		}
	}
	if api.callCount() != 0 || cli.callCount() != 0 {
		t.Fatalf("calls: api %d cli %d", api.callCount(), cli.callCount())
	}
}

func TestOnlyATieredPinnedEntryIsAnAnthropicReserve(t *testing.T) {
	p := haikuProfile()
	good := string(priceTable(t, p))
	if _, err := judge.BindPricing(p, []byte(good)); err != nil {
		t.Fatal(err)
	}
	// the pinned Haiku entry with a cheaper tier: tiered, valid, but not the pinned tariff
	cheaper := strings.Replace(good, `"input":100000000000`, `"input":1000`, 1)
	if cheaper == good {
		t.Fatal("test fixture did not change the entry")
	}
	if _, err := judge.BindPricing(p, []byte(cheaper)); err == nil {
		t.Error("an entry that deviates from the pinned tariff was accepted")
	}
	// non-anthropic profiles cannot be bound at all
	if _, err := judge.BindPricing(fakeProfile(), []byte(good)); err == nil {
		t.Error("a CLI profile was bound")
	}
	_ = rundb.FundingAnthropic
}
