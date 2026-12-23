package g3

import (
	"encoding/json"

	"path/filepath"

	"testing"

	"github.com/YegorMy/minerva/experiments/g3/judge"
)

// A standalone synthetic run reports its own local accounting read-only.
func TestStandaloneSyntheticReportIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	api := newFakeMessagesAPI(t)
	cases, _ := judge.SyntheticCases()
	expect := map[string]string{}
	for _, c := range cases {
		expect[c.Packet.BlindID] = c.Expected
	}
	api.verdict = func(blind string) string { return expect[blind] }
	jp, pt := filepath.Join(dir, "judge.json"), filepath.Join(dir, "table.json")
	writeFile(t, jp, map[string]any{"provider": "anthropic", "base_url": api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium", "schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	if _, _, err := exec("price-table", "anthropic", "--profile", jp, "--model", "claude-haiku-5-5", "--out", pt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	runDir := filepath.Join(dir, "synth")
	synth := func(out string) error {
		_, _, err := exec("judge", "synthetic", "--run", runDir, "--judge-profile", jp, "--price-table", pt, "--max-usd", "5", "--allow-hosted", "--out", out)
		return err
	}
	if err := synth(filepath.Join(dir, "r1.json")); err != nil {
		t.Fatal(err)
	}
	var rep parsedReport
	out, _, err := exec("report", "--run", runDir)
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || len(rep.Scopes) != 1 {
		t.Fatalf("report %q %v", out, err)
	}
	if sc := rep.Scopes[0]; sc.Scope != judge.SyntheticScope || sc.Billing != "metered" || sc.Calls != len(cases) || sc.Settled <= 0 {
		t.Fatalf("scope %+v", sc)
	}
	before := cliJournal(t, runDir)
	if _, _, err := exec("report", "--run", runDir, "--judge-plan", jp); err == nil {
		t.Fatal("answer-side flag accepted")
	}
	if _, _, err := exec("report", "--run", runDir); err != nil || cliJournal(t, runDir) != before {
		t.Fatal("report changed journal", err)
	}
	posts := api.posts.Load()
	if err := synth(filepath.Join(dir, "r2.json")); err != nil || api.posts.Load() != posts {
		t.Fatal("replay paid", err)
	}
}
