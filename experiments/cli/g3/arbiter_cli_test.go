package g3

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/g3fx"
)

var scopeManifest = map[string][]string{"dev": {"conv_d1"}, "cal": {"conv_k1"}, "eval": {"conv_a", "conv_b", "conv_c"}}

func TestScopeCheckReportsSealedArbiterAcceptsOnlyWhenPositive(t *testing.T) {
	items := g3fx.DefaultItems()
	for i := range items {
		if items[i].Case == "c-01" {
			items[i].VerdictOutcome = "needs_review"
		}
	}
	fx, manifest := evalPacksFixture(t, scopeManifest, func(o *g3fx.SuiteOpts) {
		o.Items = items
		o.Arbiter = &g3fx.ArbiterOpts{Decisions: []g3fx.ArbDecision{{Case: "c-01", Outcome: "accept"}}}
	})
	out, stderr, err := exec("scope", "check", "--root", fx.Root, "--split", "eval", "--freeze-sha", string(fx.FreezeSHA), "--split-manifest", manifest)
	var rep map[string]any
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || rep["arbiter_accepts"] != float64(1) || rep["denominator"] != float64(6) {
		t.Fatalf("scope check: %q %q %v", out, stderr, err)
	}
	for _, leak := range []string{"c-01", "Какой", g3fx.SentinelGold, g3fx.SentinelCase, "A-1"} {
		if strings.Contains(out+stderr, leak) {
			t.Fatalf("scope check prints %q", leak)
		}
	}
	// no arbiter at all: the key is absent, nothing else moves
	fx2, manifest2 := evalPacksFixture(t, scopeManifest)
	out, _, err = exec("scope", "check", "--root", fx2.Root, "--split", "eval", "--freeze-sha", string(fx2.FreezeSHA), "--split-manifest", manifest2)
	if err != nil || strings.Contains(out, "arbiter") {
		t.Fatalf("scope check without arbiter: %q %v", out, err)
	}
	// an arbiter with zero accepts: same
	fx3, manifest3 := evalPacksFixture(t, scopeManifest, func(o *g3fx.SuiteOpts) {
		o.Arbiter = &g3fx.ArbiterOpts{Decisions: []g3fx.ArbDecision{{Case: "c-01", Outcome: "exclude"}}}
	})
	out, _, err = exec("scope", "check", "--root", fx3.Root, "--split", "eval", "--freeze-sha", string(fx3.FreezeSHA), "--split-manifest", manifest3)
	if err != nil || strings.Contains(out, "arbiter") {
		t.Fatalf("scope check with zero accepts: %q %v", out, err)
	}
}
