package projection

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic split manifest in the shape written by g3/scripts/split.py (families[].split and
// families[].conversation_ids); IDs and values are fake.
func writeSplitManifest(t *testing.T, dir string, fams ...[2]any) string {
	t.Helper()
	var fs []map[string]any
	for i, f := range fams {
		fs = append(fs, map[string]any{"family_id": "fam" + string(rune('a'+i)), "split": f[0], "conversation_ids": f[1], "visible_bytes": 1})
	}
	b, _ := json.Marshal(map[string]any{"families": fs, "extra": "ignored"})
	p := filepath.Join(dir, "split-manifest.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestScopeGeneratorWritesSortedFilesAndReportsOnlyCountsAndHashes(t *testing.T) {
	dir := t.TempDir()
	man := writeSplitManifest(t, dir,
		[2]any{"dev", []string{"d3", "d1"}}, [2]any{"dev", []string{"d2"}},
		[2]any{"cal", []string{"c2", "c1"}}, [2]any{"eval", []string{"e1", "e2", "e3"}})
	out := filepath.Join(dir, "scope")
	rep, err := GenerateScopes(context.Background(), ScopeRequest{SplitManifest: man, OutDir: out, Splits: []string{"dev", "cal", "eval"},
		Expect: map[string]int{"dev": 3, "cal": 2}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"dev": {"d1", "d2", "d3"}, "cal": {"c1", "c2"}, "eval": {"e1", "e2", "e3"}}
	for _, sr := range rep.Splits {
		file := filepath.Join(out, sr.Split+".ids")
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != strings.Join(want[sr.Split], "\n")+"\n" || sr.Count != len(want[sr.Split]) || sr.ScopeSHA256 != sha256Hex(b) {
			t.Fatalf("%s: %q %+v", sr.Split, b, sr)
		}
		if info, _ := os.Stat(file); info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode %v", file, info.Mode())
		}
		// the same function the projection tool uses reads it back to the same hash.
		sc, err := ReadScope(file)
		if err != nil || sc.SHA256 != sr.ScopeSHA256 {
			t.Fatalf("ReadScope %+v %v", sc, err)
		}
	}
	if len(rep.Splits) != 3 || rep.Status != "ok" || rep.SplitManifestSHA256 != sha256File(t, man) {
		t.Fatalf("report %+v", rep)
	}
	js, _ := json.Marshal(rep)
	for _, id := range []string{"d1", "c1", "e1"} {
		if bytes.Contains(js, []byte(`"`+id+`"`)) {
			t.Fatalf("report prints an ID: %s", js)
		}
	}
}

func TestScopeGeneratorRefusesDisjointnessViolationAndWritesNothing(t *testing.T) {
	cases := map[string][]any{
		"dev/cal overlap":  {[2]any{"dev", []string{"a", "b"}}, [2]any{"cal", []string{"b", "c"}}, [2]any{"eval", []string{"e"}}},
		"cal/eval overlap": {[2]any{"dev", []string{"a"}}, [2]any{"cal", []string{"c"}}, [2]any{"eval", []string{"c"}}},
		"dev/eval overlap": {[2]any{"dev", []string{"a"}}, [2]any{"cal", []string{"c"}}, [2]any{"eval", []string{"a"}}},
	}
	for name, fams := range cases {
		dir := t.TempDir()
		var fs [][2]any
		for _, f := range fams {
			fs = append(fs, f.([2]any))
		}
		man := writeSplitManifest(t, dir, fs...)
		out := filepath.Join(dir, "scope")
		// the overlap with eval is refused even when only dev and cal are requested.
		_, err := GenerateScopes(context.Background(), ScopeRequest{SplitManifest: man, OutDir: out, Splits: []string{"dev", "cal"}})
		mustCode(t, err, "scope_overlap")
		if exists(out) {
			t.Fatalf("%s: files written despite the violation", name)
		}
	}
}

func TestScopeGeneratorOtherRefusals(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	ok := writeSplitManifest(t, dir, [2]any{"dev", []string{"a"}}, [2]any{"cal", []string{"b"}})
	req := func(out string) ScopeRequest {
		return ScopeRequest{SplitManifest: ok, OutDir: filepath.Join(dir, out), Splits: []string{"dev", "cal"}}
	}
	r := req("count")
	r.Expect = map[string]int{"dev": 2}
	_, err := GenerateScopes(ctx, r)
	mustCode(t, err, "scope_count_mismatch")
	r = req("unknown")
	r.Splits = []string{"dev", "eval"}
	_, err = GenerateScopes(ctx, r)
	mustCode(t, err, "scope_empty")
	// duplicate inside one split (across two families).
	dup := writeSplitManifest(t, t.TempDir(), [2]any{"dev", []string{"a"}}, [2]any{"dev", []string{"a"}})
	_, err = GenerateScopes(ctx, ScopeRequest{SplitManifest: dup, OutDir: filepath.Join(dir, "dup"), Splits: []string{"dev"}})
	mustCode(t, err, "scope_duplicate")
	// bad splits and malformed manifests.
	r = req("bad")
	r.Splits = []string{"train"}
	_, err = GenerateScopes(ctx, r)
	mustCode(t, err, "split_invalid")
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"families": "no"}`), 0600)
	_, err = GenerateScopes(ctx, ScopeRequest{SplitManifest: bad, OutDir: filepath.Join(dir, "badout"), Splits: []string{"dev"}})
	mustCode(t, err, "split_manifest_invalid")
	// existing output files are never overwritten, and nothing partial is written.
	out := filepath.Join(dir, "exists")
	os.MkdirAll(out, 0700)
	os.WriteFile(filepath.Join(out, "cal.ids"), []byte("mine\n"), 0600)
	_, err = GenerateScopes(ctx, req("exists"))
	mustCode(t, err, "out_exists")
	if b, _ := os.ReadFile(filepath.Join(out, "cal.ids")); string(b) != "mine\n" || exists(filepath.Join(out, "dev.ids")) {
		t.Fatal("existing scope file touched or partial output written")
	}
	// the happy path still works for the same manifest (the refusals did not poison anything).
	if _, err := GenerateScopes(ctx, req("fine")); err != nil {
		t.Fatal(err)
	}
}
