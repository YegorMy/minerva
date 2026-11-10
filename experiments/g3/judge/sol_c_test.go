package judge_test

import (
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	"context"
	"fmt"
	"os"
	"testing"
)

func TestSolCAnthropicBarePlanCannotUseSubscriptionPath(t *testing.T) {
	w := apiWorld(t, 1, haikuSettings)
	p, ps := w.build(t) // BuildPlan does not attach pricing automatically.
	b := newAPIJudge(haikuProfile())
	b.respond = func(string, int) runner.Completion { return apiOK("yes") }
	o := opts(t)
	o.ProfileBytes = []byte(haikuSettings)
	dir := t.TempDir()
	if err := judge.Register(dir, b, p, ps, w.sel, o); err != nil {
		return
	}
	rep, err := judge.Run(context.Background(), dir, b, p, ps, w.sel, o)
	if b.callCount() != 0 {
		t.Fatalf("API calls without Anthropic funding or reserve: %d report=%+v err=%v", b.callCount(), rep, err)
	}
}

func TestSolCLegacyFlatTableCannotFundAnthropic(t *testing.T) {
	for _, version := range []string{"price-table/1", "price-table/2"} {
		t.Run(version, func(t *testing.T) {
			prof := haikuProfile()
			raw := []byte(fmt.Sprintf(`{"version":%q,"entries":[{"runner_profile_id":%q,"mode":"rates","rates":{"input":1,"output":1,"cache_read":1,"cache_write":1},"reserve":{"pico_per_call":1,"applies_when":{"max_input_bytes":131072,"max_output_tokens":8192}}}]}`, version, model.RunnerProfileDigest(prof)))
			binding, err := judge.BindPricing(prof, raw)
			if err != nil {
				return
			}
			w := apiWorld(t, 1, haikuSettings)
			p, ps := w.build(t)
			p = p.WithPricing(binding)
			b := newAPIJudge(prof)
			b.respond = func(string, int) runner.Completion { return apiOK("yes") }
			o := apiOpts(t, haikuSettings, anthropicFunding(t), 100, raw)
			dir := t.TempDir()
			if err := judge.Register(dir, b, p, ps, w.sel, o); err != nil {
				return
			}
			rep, err := judge.Run(context.Background(), dir, b, p, ps, w.sel, o)
			if b.callCount() != 0 {
				t.Fatalf("API calls with 1-pico reserve and 100-pico subcap: %d exposure=%+v err=%v", b.callCount(), rep.Exposure, err)
			}
		})
	}
}

func TestSolCLedgerLossStopsFurtherCalls(t *testing.T) {
	for _, mode := range []string{"missing", "empty"} {
		t.Run(mode, func(t *testing.T) {
			prof := haikuProfile()
			table := priceTable(t, prof)
			w := apiWorld(t, 1, haikuSettings)
			p, ps := pricedPlan(t, w, prof, table)
			f := anthropicFunding(t)
			o := apiOpts(t, haikuSettings, f, 10*usd, table)
			o.Concurrency = 1
			b := newAPIJudge(prof)
			first := true
			b.respond = func(string, int) runner.Completion {
				if first {
					first = false
					var err error
					if mode == "missing" {
						err = os.Remove(f.LedgerPath)
					} else {
						err = os.WriteFile(f.LedgerPath, nil, 0600)
					}
					if err != nil {
						panic(err)
					}
				}
				return apiOK("yes")
			}
			dir := t.TempDir()
			if err := judge.Register(dir, b, p, ps, w.sel, o); err != nil {
				t.Fatal(err)
			}
			_, err := judge.Run(context.Background(), dir, b, p, ps, w.sel, o)
			if b.callCount() != 1 {
				t.Fatalf("%d calls after ledger %s, want only the already admitted first call; err=%v", b.callCount(), mode, err)
			}
		})
	}
}
