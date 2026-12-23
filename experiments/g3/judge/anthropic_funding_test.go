package judge_test

import (
	"context"
	"fmt"
	"github.com/YegorMy/minerva/experiments/g3/judge"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"

	"testing"
)

func TestAnthropicBarePlanCannotUseSubscriptionPath(t *testing.T) {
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

func TestLegacyFlatTableCannotFundAnthropic(t *testing.T) {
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
			o := apiOpts(t, haikuSettings, 100, raw)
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
