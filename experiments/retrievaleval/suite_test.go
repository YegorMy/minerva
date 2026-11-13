package eval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func testSuite(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	entries, err := os.ReadDir("../../testdata/eval/m0a")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join("../../testdata/eval/m0a", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "manifest.json")
}

func rewriteJSON(t *testing.T, path string, mutate func(map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	mutate(v)
	b, err = json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadPinsCorpusBytesAndSeparatesGold(t *testing.T) {
	p := testSuite(t)
	s, err := Load(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Cases) != 12 || len(s.Corpora) != 4 {
		t.Fatalf("unexpected suite shape")
	}
	before := string(s.Corpora["base"].Data)
	if err := os.WriteFile(filepath.Join(filepath.Dir(p), "base.json"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if string(s.Corpora["base"].Data) != before {
		t.Fatal("loaded corpus was not a snapshot")
	}
	if _, err := Load(context.Background(), p); err == nil {
		t.Fatal("changed corpus digest accepted")
	}
}

func TestRejectInvalidManifestWithoutOpeningStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"not_synthetic", func(m map[string]any) { m["synthetic"] = false }},
		{"unknown_field", func(m map[string]any) { m["secret_option"] = true }},
		{"escape", func(m map[string]any) { m["cases"] = "../cases.json" }},
		{"unbounded_limit", func(m map[string]any) { m["limit"] = 1000000 }},
		{"duplicate_corpus", func(m map[string]any) { c := m["corpora"].([]any); m["corpora"] = append(c, c[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testSuite(t)
			rewriteJSON(t, p, tc.mutate)
			if _, err := Load(context.Background(), p); err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
}

func TestGoldFamilyCannotCrossSplits(t *testing.T) {
	p := testSuite(t)
	path := filepath.Join(filepath.Dir(p), "cases.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cs []Case
	if err := json.Unmarshal(b, &cs); err != nil {
		t.Fatal(err)
	}
	cs[1].Split = "holdout"
	b, err = json.Marshal(cs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(context.Background(), p); err == nil {
		t.Fatal("translated/related family crossed split")
	}
}

func TestSuiteSymlinkCannotReadOutsideRoot(t *testing.T) {
	p := testSuite(t)
	outside := filepath.Join(t.TempDir(), "cases.json")
	if err := os.WriteFile(outside, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(filepath.Dir(p), "escaped.json")); err != nil {
		t.Fatal(err)
	}
	rewriteJSON(t, p, func(m map[string]any) { m["cases"] = "escaped.json" })
	if _, err := Load(context.Background(), p); err == nil {
		t.Fatal("external symlink accepted")
	}
}

func TestLoadHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Load(ctx, testSuite(t)); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}

func TestM0cDevSuiteLoadsWithRetrievalCategories(t *testing.T) {
	s, err := Load(context.Background(), "../../testdata/eval/m0c/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Cases) < 40 {
		t.Fatal("incomplete dev matrix")
	}
	categories, directions, families := map[string]bool{}, map[string]bool{}, map[string]bool{}
	absent := 0
	for _, c := range s.Cases {
		if c.Kind != "search" || c.Split != "dev" || c.Category == "" || c.SourceLanguage == "" {
			t.Fatalf("unclassified case %s", c.ID)
		}
		categories[c.Category], directions[c.Language+"->"+c.SourceLanguage], families[c.Family] = true, true, true
		if c.NoMatch {
			absent++
		}
	}
	for _, category := range []string{"cross-language", "morphology", "paraphrase", "negation", "identifiers", "absence"} {
		if !categories[category] {
			t.Fatalf("missing category %s", category)
		}
	}
	if !directions["ru->en"] || !directions["en->ru"] || absent == 0 || len(families) < 2 {
		t.Fatal("incomplete language/family matrix")
	}
	c := s.Cases[0]
	c.Category = "unknown"
	if validateCase(c, s.Corpora) == nil {
		t.Fatal("unknown category accepted")
	}
	c = s.Cases[0]
	c.SourceLanguage = "unknown"
	if validateCase(c, s.Corpora) == nil {
		t.Fatal("unknown source language accepted")
	}
}
