package g3

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/judge"
	"aluna/minerva/model"
	"aluna/minerva/pricetable"
	"aluna/minerva/runner"
)

// Follow-up delta c: `minerva-lab g3 price-table anthropic` writes the price-table/2 of an API judge
// from the exact profile bytes. Delta d: `judge synthetic` runs the G12 cases on the real judge
// through the metered admission. No network: the Messages API is an httptest server.

const (
	haikuJSON  = `{"provider":"anthropic","model":"claude-haiku-5-5","reasoning_effort":"medium","schema_mode":"native","max_output_tokens":8192,"api_key_env":"MINERVA_ANTHROPIC_API_KEY"}`
	sonnetJSON = `{"provider":"anthropic","model":"claude-sonnet-5-5","reasoning_effort":"high","schema_mode":"native","max_output_tokens":8192,"api_key_env":"MINERVA_ANTHROPIC_API_KEY"}`
)

func writeRaw(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

type ptOut struct {
	SHA256  string `json:"sha256"`
	Entries []struct {
		Model       string `json:"model"`
		ReservePico int64  `json:"reserve_pico"`
	} `json:"entries"`
}

func TestPriceTableAnthropicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	hp, sp := writeRaw(t, dir, "haiku.json", haikuJSON), writeRaw(t, dir, "sonnet.json", sonnetJSON)
	out1 := filepath.Join(dir, "out", "pt1.json")
	stdout, stderr, err := exec("price-table", "anthropic", "--profile", hp, "--model", "claude-haiku-5-5", "--out", out1)
	if err != nil {
		t.Fatalf("%v %s", err, stderr)
	}
	b1, _ := os.ReadFile(out1)
	var po ptOut
	if json.Unmarshal([]byte(stdout), &po) != nil || po.SHA256 != string(ident.HashBytes(b1)) || len(po.Entries) != 1 {
		t.Fatalf("stdout %q", stdout)
	}
	hprof, err := profileFromSettings([]byte(haikuJSON))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := pricetable.HardReservePico("claude-haiku-5-5", 8192)
	if po.Entries[0].ReservePico != want || po.Entries[0].Model != "claude-haiku-5-5" {
		t.Fatalf("reserve %+v want %d", po.Entries, want)
	}
	// stable bytes with one trailing newline; Parse and Reserve accept it for exactly that profile
	if len(b1) == 0 || b1[len(b1)-1] != '\n' || bytes.HasSuffix(b1, []byte("\n\n")) {
		t.Fatalf("trailing newline policy: %q", b1[max(0, len(b1)-3):])
	}
	tb, err := pricetable.Parse(b1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tb.Reserve(hprof, runner.Request{Limits: runner.Limits{MaxOutputTokens: hprof.MaxOutputTokens}}); err != nil || got != want {
		t.Fatalf("Reserve %d %v", got, err)
	}
	if _, err := judge.BindPricing(hprof, b1); err != nil {
		t.Fatalf("the judge cannot bind the generated table: %v", err)
	}
	if string(model.RunnerProfileDigest(hprof)) == "" || !strings.Contains(string(b1), model.RunnerProfileDigest(hprof)) {
		t.Fatal("entry is not keyed by the semantic profile digest")
	}
	// determinism: the same inputs, another file, the same bytes
	out2 := filepath.Join(dir, "pt2.json")
	if _, _, err := exec("price-table", "anthropic", "--profile", hp, "--model", "claude-haiku-5-5", "--out", out2); err != nil {
		t.Fatal(err)
	}
	if b2, _ := os.ReadFile(out2); !bytes.Equal(b1, b2) {
		t.Fatal("not deterministic")
	}
	// two entries (primary + Sonnet reference) in one file, in any flag order
	both1, both2 := filepath.Join(dir, "both1.json"), filepath.Join(dir, "both2.json")
	if _, _, err := exec("price-table", "anthropic", "--profile", hp, "--model", "claude-haiku-5-5", "--profile", sp, "--model", "claude-sonnet-5-5", "--out", both1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := exec("price-table", "anthropic", "--profile", sp, "--model", "claude-sonnet-5-5", "--profile", hp, "--model", "claude-haiku-5-5", "--out", both2); err != nil {
		t.Fatal(err)
	}
	c1, _ := os.ReadFile(both1)
	c2, _ := os.ReadFile(both2)
	if !bytes.Equal(c1, c2) {
		t.Fatal("entry order depends on flag order")
	}
	tb2, err := pricetable.Parse(c1)
	if err != nil {
		t.Fatal(err)
	}
	sprof, _ := profileFromSettings([]byte(sonnetJSON))
	for _, p := range []runner.Profile{hprof, sprof} {
		if r, err := tb2.Reserve(p, runner.Request{Limits: runner.Limits{MaxOutputTokens: p.MaxOutputTokens}}); err != nil || r <= 0 {
			t.Fatalf("%s: %d %v", p.Model, r, err)
		}
	}
}

func TestPriceTableAnthropicRefusals(t *testing.T) {
	dir := t.TempDir()
	hp, sp := writeRaw(t, dir, "haiku.json", haikuJSON), writeRaw(t, dir, "sonnet.json", sonnetJSON)
	cli := writeRaw(t, dir, "cli.json", `{"provider":"claude-cli","model":"haiku","model_revision":"r1","binary_path":"/usr/bin/true"}`)
	big := writeRaw(t, dir, "big.json", strings.Replace(haikuJSON, `"max_output_tokens":8192`, `"max_output_tokens":200000`, 1))
	existing := writeRaw(t, dir, "existing.json", "keep me")
	out := func(n string) string { return filepath.Join(dir, n) }
	cases := map[string][]string{
		"unpinned model":              {"--profile", writeRaw(t, dir, "opus.json", strings.Replace(haikuJSON, "claude-haiku-5-5", "claude-opus-5-5", 1)), "--model", "claude-opus-5-5", "--out", out("a")},
		"model differs from profile":  {"--profile", hp, "--model", "claude-sonnet-5-5", "--out", out("b")},
		"not an anthropic profile":    {"--profile", cli, "--model", "claude-haiku-5-5", "--out", out("c")},
		"max output above profile":    {"--profile", hp, "--model", "claude-haiku-5-5", "--max-output-tokens", "9000", "--out", out("d")},
		"max output above 128000":     {"--profile", big, "--model", "claude-haiku-5-5", "--max-output-tokens", "130000", "--out", out("e")},
		"profile output above 128000": {"--profile", big, "--model", "claude-haiku-5-5", "--out", out("f")},
		"max output below the profile (the table would not cover its calls)": {"--profile", hp, "--model", "claude-haiku-5-5", "--max-output-tokens", "4096", "--out", out("g")},
		"existing out":         {"--profile", hp, "--model", "claude-haiku-5-5", "--out", existing},
		"no out":               {"--profile", hp, "--model", "claude-haiku-5-5"},
		"no profile":           {"--model", "claude-haiku-5-5", "--out", out("h")},
		"profile/model counts": {"--profile", hp, "--profile", sp, "--model", "claude-haiku-5-5", "--out", out("i")},
		"same profile twice":   {"--profile", hp, "--model", "claude-haiku-5-5", "--profile", hp, "--model", "claude-haiku-5-5", "--out", out("j")},
		"unreadable profile":   {"--profile", out("missing.json"), "--model", "claude-haiku-5-5", "--out", out("k")},
		"unknown flag":         {"--profile", hp, "--model", "claude-haiku-5-5", "--bogus", "1", "--out", out("l")},
		"positional":           {"--profile", hp, "--model", "claude-haiku-5-5", "--out", out("m"), "extra"},
		"non-numeric max":      {"--profile", hp, "--model", "claude-haiku-5-5", "--max-output-tokens", "lots", "--out", out("n")},
		"zero max input bytes": {"--profile", hp, "--model", "claude-haiku-5-5", "--max-input-bytes", "0", "--out", out("o")},
	}
	for name, args := range cases {
		stdout, _, err := exec(append([]string{"price-table", "anthropic"}, args...)...)
		if err == nil || stdout != "" {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep me" {
		t.Fatal("an existing --out was overwritten")
	}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o"} {
		if _, err := os.Stat(out(n)); err == nil {
			t.Errorf("a refused run created %s", n)
		}
	}
}

func TestPriceTableAnthropicIsDocumented(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "never")
	for _, args := range [][]string{{"price-table", "--help"}, {"price-table", "anthropic", "-h"}} {
		out, stderr, err := exec(append(args, "--out", missing)...)
		if err != nil || stderr != "" {
			t.Fatalf("%v: %v", args, err)
		}
		for _, w := range []string{"--profile", "--model", "--max-output-tokens", "--max-input-bytes", "--out", "price-table/2", "sha256", "reserve", "newline", "never overwritten", "Example"} {
			if !strings.Contains(out, w) {
				t.Errorf("%v: help lacks %q", args, w)
			}
		}
	}
	root, _, _ := exec("--help")
	if !strings.Contains(root, "price-table") || !strings.Contains(root, "judge synthetic") {
		t.Error("root help lacks price-table or judge synthetic")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("help created files")
	}
}

// ---- judge synthetic ----

func TestJudgeSyntheticEndToEndAndCalibrateBinding(t *testing.T) {
	dir := t.TempDir()
	api := newFakeMessagesAPI(t)
	cases, err := judge.SyntheticCases()
	if err != nil {
		t.Fatal(err)
	}
	expect := map[string]string{}
	for _, c := range cases {
		expect[c.Packet.BlindID] = c.Expected
	}
	api.verdict = func(blind string) string { return expect[blind] }
	jprof := filepath.Join(dir, "haiku-api.json")
	writeFile(t, jprof, map[string]any{"provider": "anthropic", "base_url": api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium",
		"schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	pt := filepath.Join(dir, "price-table.json")
	if _, stderr, err := exec("price-table", "anthropic", "--profile", jprof, "--model", "claude-haiku-5-5", "--out", pt); err != nil {
		t.Fatalf("price-table: %v %s", err, stderr)
	}
	anthLedger := filepath.Join(dir, "anthropic-budget", "ledger.jsonl")
	if err := os.MkdirAll(filepath.Dir(anthLedger), 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "synth-run")
	res1, res2 := filepath.Join(dir, "res", "synthetic-1.json"), filepath.Join(dir, "res", "synthetic-2.json")
	base := []string{"judge", "synthetic", "--run", runDir, "--judge-profile", jprof, "--price-table", pt, "--allow-hosted", "--concurrency", "1",
		"--funding", "anthropic", "--anthropic-ledger", anthLedger, "--max-usd", "5"}

	// local validation first: no key, no funding, an existing --out: nothing sent, nothing written
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", "")
	if _, _, err := exec(append(append([]string{}, base...), "--out", res1)...); err == nil {
		t.Fatal("ran without a key")
	}
	if _, _, err := exec("judge", "synthetic", "--run", runDir, "--judge-profile", jprof, "--price-table", pt, "--allow-hosted", "--out", res1); err == nil {
		t.Fatal("ran without funding")
	}
	if api.posts.Load() != 0 {
		t.Fatalf("%d requests before the run was valid", api.posts.Load())
	}
	if _, err := os.Stat(anthLedger); err == nil {
		t.Fatal("a refused run wrote the ledger")
	}
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	if _, _, err := exec(append(append([]string{}, base...), "--out", jprof)...); err == nil || api.posts.Load() != 0 {
		t.Fatalf("existing --out accepted: %v (%d requests)", err, api.posts.Load())
	}

	out, stderr, err := exec(append(append([]string{}, base...), "--out", res1)...)
	if err != nil {
		t.Fatalf("judge synthetic: %v %s", err, stderr)
	}
	if api.posts.Load() != int64(len(cases)) {
		t.Fatalf("%d requests for %d cases", api.posts.Load(), len(cases))
	}
	jb, _ := os.ReadFile(jprof)
	var r judge.SyntheticResult
	fileBytes, _ := os.ReadFile(res1)
	if err := ident.DecodeJSON(fileBytes, &r); err != nil {
		t.Fatalf("result file: %v", err)
	}
	if !r.Run || r.Total != len(cases) || r.Passed != len(cases) || r.SemanticClaim || r.JudgeID != judge.DefaultIdentity(jb).ID() || r.CasesSHA != judge.SyntheticCasesSHA() {
		t.Fatalf("result %+v", r)
	}
	if !strings.Contains(out, string(r.JudgeID)) {
		t.Fatalf("stdout does not show the result: %q", out)
	}
	if lineCount(anthLedger) != 1 || !strings.Contains(readFile(t, anthLedger), `"stage":"judge-synthetic"`) {
		t.Fatalf("ledger: %s", readFile(t, anthLedger))
	}
	// resume after a restart: no request, the same result bytes in a new file
	if _, _, err := exec(append(append([]string{}, base...), "--out", res2)...); err != nil {
		t.Fatal(err)
	}
	if api.posts.Load() != int64(len(cases)) {
		t.Fatalf("resume sent %d more requests", api.posts.Load()-int64(len(cases)))
	}
	if b2, _ := os.ReadFile(res2); !bytes.Equal(fileBytes, b2) {
		t.Fatal("resumed result differs")
	}
	if hits := grepTree(t, dir, fakeKey); len(hits) != 0 {
		t.Fatalf("the key reached disk: %v", hits)
	}
	if strings.Contains(out+stderr, fakeKey) {
		t.Fatal("output names the key")
	}
	// the legacy CLI judge has no synthetic path here
	cliProf := writeRaw(t, dir, "cli.json", `{"provider":"claude-cli","note":"x"}`)
	if _, _, err := exec("judge", "synthetic", "--run", runDir, "--judge-profile", cliProf, "--out", filepath.Join(dir, "res", "x.json")); err == nil {
		t.Fatal("judge synthetic accepted a non-API profile")
	}
}
