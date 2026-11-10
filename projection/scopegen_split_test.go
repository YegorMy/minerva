package projection

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// SplitScopes is the pure half of GenerateScopes: the same duplicate and disjointness refusals,
// nothing written, and the sha256 of the manifest bytes.
func TestSplitScopesChecksLikeGenerateScopesAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	p := writeSplitManifest(t, dir, [2]any{"dev", []string{"d1", "d2"}}, [2]any{"cal", []string{"c2", "c1"}}, [2]any{"eval", []string{"e1", "e3", "e2"}})
	raw, _ := os.ReadFile(p)
	by, sha, err := SplitScopes(raw)
	sum := sha256.Sum256(raw)
	if err != nil || sha != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha %q err %v", sha, err)
	}
	if strings.Join(by["eval"], ",") != "e1,e2,e3" || strings.Join(by["cal"], ",") != "c1,c2" || len(by["dev"]) != 2 {
		t.Fatalf("sorted ids per split: %v", by)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("SplitScopes wrote files: %d entries", len(entries))
	}
	for name, fams := range map[string][][2]any{
		"overlap":   {{"cal", []string{"x1"}}, {"eval", []string{"x1"}}},
		"duplicate": {{"eval", []string{"x1", "x1"}}},
	} {
		raw2, _ := os.ReadFile(writeSplitManifest(t, t.TempDir(), fams...))
		if _, _, err := SplitScopes(raw2); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, _, err := SplitScopes([]byte("{")); err == nil {
		t.Error("invalid manifest accepted")
	}
}
