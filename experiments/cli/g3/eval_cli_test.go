package g3

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/g3/g3fx"
)

// scope check: the offline E02 caller. Reader union == the canonical split manifest, nothing written.

func evalPacksFixture(t *testing.T, manifest map[string][]string, mod ...func(*g3fx.SuiteOpts)) (g3fx.Suite, string) {
	t.Helper()
	x := g3fx.Ref("conv_b", "evt_b1", 1, 0, g3fx.PartSHA("x"), 10)
	y := g3fx.Ref("conv_b", "evt_b2", 1, 0, g3fx.PartSHA("y"), 20)
	a := g3fx.PackOpts{ID: "A", Conversations: map[string]string{"c01": "conv_a", "c02": "conv_b"}, Refs: map[string]map[string]any{
		"A/c01.m0001.p0": g3fx.Ref("conv_a", "evt_a1", 1, 0, g3fx.PartSHA("x"), 10), "A/c02.m0001.p0": x}}
	b := g3fx.PackOpts{ID: "B", Conversations: map[string]string{"c01": "conv_b", "c02": "conv_c"}, Refs: map[string]map[string]any{
		"B/c01.m0001.p0": y, "B/c02.m0001.p0": g3fx.Ref("conv_c", "evt_c1", 1, 0, g3fx.PartSHA("x"), 10)}}
	path, sha := g3fx.WriteSplitManifest(t, manifest)
	o := g3fx.SuiteOpts{Split: "eval", Packs: []g3fx.PackOpts{a, b}, SplitManifestSHA: sha}
	for _, m := range mod {
		m(&o)
	}
	return g3fx.WriteSuite(t, o), path
}

func TestScopeCheckComparesTheReaderUnionWithTheCanonicalSplitManifest(t *testing.T) {
	fx, manifest := evalPacksFixture(t, map[string][]string{"dev": {"conv_d1"}, "cal": {"conv_k1"}, "eval": {"conv_a", "conv_b", "conv_c"}})
	args := []string{"scope", "check", "--root", fx.Root, "--split", "eval", "--freeze-sha", string(fx.FreezeSHA), "--split-manifest", manifest}
	out, stderr, err := exec(args...)
	var rep struct {
		Conversations int    `json:"conversations"`
		Denominator   int    `json:"denominator"`
		ManifestSHA   string `json:"split_manifest_sha256"`
		ScopeSHA      string `json:"scope_sha256"`
	}
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || rep.Conversations != 3 || rep.Denominator != 6 || rep.ManifestSHA == "" || rep.ScopeSHA != string(fx.ScopeSHA) {
		t.Fatalf("scope check: %q %q %v", out, stderr, err)
	}
	for _, leak := range []string{"conv_a", "conv_b", "Какой", g3fx.SentinelGold} {
		if strings.Contains(out+stderr, leak) {
			t.Fatalf("scope check prints %q", leak)
		}
	}
	for name, m := range map[string]map[string][]string{
		"a dev id inside the eval packs": {"dev": {"conv_a"}, "cal": {"conv_k1"}, "eval": {"conv_b", "conv_c", "conv_z"}},
		"a missing eval id":              {"dev": {"conv_d1"}, "cal": {"conv_k1"}, "eval": {"conv_a", "conv_b", "conv_c", "conv_e"}},
		"an extra id in the packs":       {"dev": {"conv_d1"}, "cal": {"conv_k1"}, "eval": {"conv_a", "conv_b"}},
		"splits that overlap":            {"dev": {"conv_d1"}, "cal": {"conv_a"}, "eval": {"conv_a", "conv_b", "conv_c"}},
	} {
		// a complete fixture of its own (root, freeze and manifest agree), so only the semantic rule can refuse it
		fx2, other := evalPacksFixture(t, m)
		bad := []string{"scope", "check", "--root", fx2.Root, "--split", "eval", "--freeze-sha", string(fx2.FreezeSHA), "--split-manifest", other}
		if out, _, err := exec(bad...); err == nil || out != "" {
			t.Errorf("%s: accepted (%q)", name, out)
		}
	}
	// the hash gate on its own: a manifest the freeze does not pin
	_, foreign := evalPacksFixture(t, map[string][]string{"dev": {"conv_d9"}, "cal": {"conv_k1"}, "eval": {"conv_a", "conv_b", "conv_c"}})
	hashBad := append([]string{}, args...)
	hashBad[len(hashBad)-1] = foreign
	if out, _, err := exec(hashBad...); err == nil || out != "" {
		t.Errorf("a manifest that differs from the freeze pin was accepted (%q)", out)
	}
	if _, _, err := exec(append(args[:len(args)-1:len(args)-1], filepath.Join(t.TempDir(), "nope.json"))...); err == nil {
		t.Error("missing manifest accepted")
	}
}

func TestO2ExportPolicyFlagsAreValidated(t *testing.T) {
	base := []string{"o2", "export", "--root", "x", "--split", "eval", "--freeze-sha", strings.Repeat("a", 64), "--run", "x", "--judge-profile", "x", "--key-file", "x", "--store", "x", "--space", "x",
		"--out", filepath.Join(t.TempDir(), "o")}
	for name, c := range map[string]struct {
		extra []string
		want  string
	}{
		"unknown policy":              {[]string{"--policy", "bogus"}, `"bogus"`},
		"cell-quota without per-cell": {[]string{"--policy", "cell-quota", "--core-per-cell", "4"}, "--per-cell is required"},
		"cell-quota without core":     {[]string{"--policy", "cell-quota", "--per-cell", "8"}, "--core-per-cell is required"},
		"cell-quota with --n":         {[]string{"--policy", "cell-quota", "--per-cell", "8", "--core-per-cell", "6", "--n", "40"}, "--n belongs to"},
		"v1 with --per-cell":          {[]string{"--per-cell", "8"}, "belong to --policy cell-quota"},
		"v1 with --cells":             {[]string{"--cells", "raw"}, "belong to --policy cell-quota"},
		"core above per-cell":         {[]string{"--policy", "cell-quota", "--per-cell", "4", "--core-per-cell", "5"}, "--core-per-cell"},
		"unknown cell":                {[]string{"--policy", "cell-quota", "--per-cell", "4", "--core-per-cell", "2", "--cells", "raw,hybrid-lunaa"}, "hybrid-lunaa"},
	} {
		_, stderr, err := exec(append(append([]string{}, base...), c.extra...)...)
		if err == nil || !strings.Contains(err.Error()+stderr, c.want) {
			t.Errorf("%s: %v (want %q)", name, err, c.want)
		}
	}
}
