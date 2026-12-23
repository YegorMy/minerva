package suite_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/experiments/g3/suite"
)

// E01: the eval scope is the union of the canonical conversations of all eval packs. A repeated
// conversation is accepted only with valid refs of THAT conversation in EVERY pack that lists it.

var partX, partY = g3fx.PartSHA("x"), g3fx.PartSHA("y")

func refKey(pack, alias string, msg, part int) string {
	return fmt.Sprintf("%s/%s.m%04d.p%d", pack, alias, msg, part)
}

func packOf(id string, convs map[string]string, refs map[string]map[string]any) g3fx.PackOpts {
	return g3fx.PackOpts{ID: id, Conversations: convs, Refs: refs}
}

func openPacks(t *testing.T, packs ...g3fx.PackOpts) (conv []string, err error) {
	t.Helper()
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Packs: packs})
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil {
		return nil, err
	}
	return l.SourceScope().Conversations, nil
}

// two packs that cut conversation conv_b into disjoint slices under different local aliases
func slicedPacks() (g3fx.PackOpts, g3fx.PackOpts) {
	a := packOf("A", map[string]string{"c01": "conv_a", "c02": "conv_b"}, map[string]map[string]any{
		refKey("A", "c01", 1, 0): g3fx.Ref("conv_a", "evt_a1", 1, 0, partX, 10),
		refKey("A", "c02", 1, 0): g3fx.Ref("conv_b", "evt_b1", 1, 0, partX, 10),
	})
	b := packOf("B", map[string]string{"c01": "conv_b", "c02": "conv_c"}, map[string]map[string]any{
		refKey("B", "c01", 1, 0): g3fx.Ref("conv_b", "evt_b2", 1, 0, partY, 20),
		refKey("B", "c02", 1, 0): g3fx.Ref("conv_c", "evt_c1", 1, 0, partX, 10),
	})
	return a, b
}

func TestE01DisjointSlicesWithDifferentAliasesPassAndTheScopeIsDeduplicated(t *testing.T) {
	a, b := slicedPacks()
	got, err := openPacks(t, a, b)
	if err != nil || strings.Join(got, ",") != "conv_a,conv_b,conv_c" {
		t.Fatalf("scope %v err %v", got, err)
	}
}

func TestE01AgreedOverlappingRefPassesAndIsNotCountedTwice(t *testing.T) {
	a, b := slicedPacks()
	shared := g3fx.Ref("conv_b", "evt_b1", 1, 0, partX, 10)
	b.Refs[refKey("B", "c01", 2, 0)] = shared // the same canonical (event, revision, part) under another local label
	got, err := openPacks(t, a, b)
	if err != nil || len(got) != 3 {
		t.Fatalf("scope %v err %v", got, err)
	}
}

func TestE01ConflictingCanonicalRefIsRefused(t *testing.T) {
	a, b := slicedPacks()
	// same canonical (evt_b1, 1, 0), another part digest
	b.Refs[refKey("B", "c01", 2, 0)] = g3fx.Ref("conv_b", "evt_b1", 1, 0, partY, 10)
	if _, err := openPacks(t, a, b); ident.CodeOf(err) != ident.CodeHashMismatch {
		t.Errorf("different part sha: %v", err)
	}
	a, b = slicedPacks()
	b.Refs[refKey("B", "c01", 2, 0)] = g3fx.Ref("conv_b", "evt_b1", 1, 0, partX, 99)
	if _, err := openPacks(t, a, b); ident.CodeOf(err) != ident.CodeHashMismatch {
		t.Errorf("different length: %v", err)
	}
	// same canonical ref bound to another conversation
	a, b = slicedPacks()
	b.Refs[refKey("B", "c02", 2, 0)] = g3fx.Ref("conv_c", "evt_b1", 1, 0, partX, 10)
	if _, err := openPacks(t, a, b); ident.CodeOf(err) != ident.CodeScopeMismatch {
		t.Errorf("different conversation: %v", err)
	}
}

func TestE01SameConversationUnderTwoAliasesOfOnePackIsRefused(t *testing.T) {
	p := packOf("A", map[string]string{"c01": "conv_a", "c02": "conv_a"}, nil)
	if _, err := openPacks(t, p); ident.CodeOf(err) != ident.CodeDuplicateID {
		t.Fatalf("%v", err)
	}
}

func TestE01RepeatedConversationNeedsValidRefsOfThatConversationInEveryPack(t *testing.T) {
	cases := map[string]func(a, b *g3fx.PackOpts){
		"no aliases member in one pack": func(a, b *g3fx.PackOpts) { b.Refs = nil },
		"empty aliases in one pack":     func(a, b *g3fx.PackOpts) { b.Refs = map[string]map[string]any{} },
		"refs of another conversation only": func(a, b *g3fx.PackOpts) {
			b.Refs = map[string]map[string]any{refKey("B", "c02", 1, 0): g3fx.Ref("conv_c", "evt_c1", 1, 0, partX, 10)}
		},
		"no aliases in either pack": func(a, b *g3fx.PackOpts) { a.Refs, b.Refs = nil, nil },
	}
	for name, mut := range cases {
		a, b := slicedPacks()
		mut(&a, &b)
		if _, err := openPacks(t, a, b); ident.CodeOf(err) != ident.CodeScopeMismatch {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a conversation in a single pack needs no aliases at all (the cal shape)
	if _, err := openPacks(t, packOf("A", map[string]string{"c01": "conv_a"}, nil), packOf("B", map[string]string{"c01": "conv_b"}, nil)); err != nil {
		t.Errorf("disjoint packs without aliases: %v", err)
	}
}

func TestE01ScopeNamesTheExactPackSetOnce(t *testing.T) {
	a, b := slicedPacks()
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Packs: []g3fx.PackOpts{a, b}, ScopePackIDs: []string{"A", "A"}})
	if _, err := open(fx, "eval", fx.FreezeSHA); err == nil {
		t.Fatal("scope [A,A] accepted for the freeze packs {A,B}")
	}
	fx = g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Packs: []g3fx.PackOpts{a, b}, ScopePackIDs: []string{"A"}})
	if _, err := open(fx, "eval", fx.FreezeSHA); err == nil {
		t.Fatal("scope [A] accepted for the freeze packs {A,B}")
	}
}

func TestE01InvalidCanonicalRefsAreRefused(t *testing.T) {
	good := func() map[string]any { return g3fx.Ref("conv_a", "evt_a1", 1, 0, partX, 10) }
	drop := func(k string) map[string]any { m := good(); delete(m, k); return m }
	set := func(k string, v any) map[string]any { m := good(); m[k] = v; return m }
	key := refKey("A", "c01", 1, 0)
	bad := map[string]map[string]map[string]any{
		"missing conversation_id":     {key: drop("conversation_id")},
		"missing event_id":            {key: drop("event_id")},
		"missing revision":            {key: drop("revision")},
		"missing part_index":          {key: drop("part_index")},
		"missing part_sha256":         {key: drop("part_sha256")},
		"missing utf8_bytes":          {key: drop("utf8_bytes")},
		"empty event_id":              {key: set("event_id", "")},
		"zero revision":               {key: set("revision", 0)},
		"negative revision":           {key: set("revision", -1)},
		"negative part_index":         {key: set("part_index", -1)},
		"bad sha":                     {key: set("part_sha256", "xyz")},
		"negative length":             {key: set("utf8_bytes", -1)},
		"foreign conversation":        {key: set("conversation_id", "conv_z")},
		"other pack prefix":           {refKey("B", "c01", 1, 0): good()},
		"unknown local alias":         {refKey("A", "c09", 1, 0): good()},
		"part index differs from key": {refKey("A", "c01", 1, 5): good()},
		"two keys one canonical ref":  {key: good(), refKey("A", "c01", 2, 0): good()},
	}
	for name, refs := range bad {
		p := packOf("A", map[string]string{"c01": "conv_a"}, refs)
		if _, err := openPacks(t, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// the same pack with a well-formed ref passes
	if _, err := openPacks(t, packOf("A", map[string]string{"c01": "conv_a"}, map[string]map[string]any{key: good()})); err != nil {
		t.Errorf("well-formed ref refused: %v", err)
	}
}

func TestE01FreezeSplitManifestShaAndScopeEquality(t *testing.T) {
	a, b := slicedPacks()
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Packs: []g3fx.PackOpts{a, b}, SplitManifestSHA: g3fx.PartSHA("manifest")})
	got, err := suite.FreezeSplitManifestSHA(fx.Root, fx.FreezeSHA)
	if err != nil || string(got) != g3fx.PartSHA("manifest") {
		t.Fatalf("freeze split manifest sha: %q %v", got, err)
	}
	if _, err := suite.FreezeSplitManifestSHA(fx.Root, ident.HashBytes([]byte("other"))); err == nil {
		t.Error("a freeze sha that does not match was accepted")
	}
	l, err := open(fx, "eval", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.CheckAgainstSplitIDs([]string{"conv_c", "conv_a", "conv_b"}); err != nil {
		t.Errorf("equal sets: %v", err)
	}
	for name, ids := range map[string][]string{"one missing": {"conv_a", "conv_b"}, "one extra": {"conv_a", "conv_b", "conv_c", "conv_d"},
		"a dev id instead": {"conv_a", "conv_b", "conv_dev"}, "empty": nil} {
		if err := l.CheckAgainstSplitIDs(ids); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
