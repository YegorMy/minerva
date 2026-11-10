package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/g3/judge"
)

// D2: a standalone synthetic run (no answer plan) has a report and an explicit, idempotent
// settlement in its recorded Anthropic ledger.
func TestStandaloneSyntheticReportAndExplicitSettlement(t *testing.T) {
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
	runDir, ledger, g3unused := filepath.Join(dir, "synth"), filepath.Join(dir, "anthropic.jsonl"), filepath.Join(dir, "g3-unused.jsonl")
	synth := func(out string) error {
		_, _, err := exec("judge", "synthetic", "--run", runDir, "--judge-profile", jp, "--price-table", pt, "--funding", "anthropic", "--anthropic-ledger", ledger, "--max-usd", "5", "--allow-hosted", "--out", out)
		return err
	}
	if err := synth(filepath.Join(dir, "r1.json")); err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Scopes []struct {
			Scope   string `json:"scope"`
			State   string `json:"allocation_state"`
			Funding string `json:"funding_source"`
			Calls   int    `json:"calls"`
			Settled int64  `json:"settled_pico"`
		} `json:"scopes"`
		Attribution struct {
			Charged int64 `json:"charged_to_g3_budget_pico"`
		} `json:"attribution"`
	}
	out, _, err := exec("report", "--run", runDir)
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || len(rep.Scopes) != 1 {
		t.Fatalf("report %q %v", out, err)
	}
	if s := rep.Scopes[0]; s.Scope != judge.SyntheticScope || s.State != "open" || s.Funding != "anthropic" || s.Calls != len(cases) || s.Settled <= 0 || rep.Attribution.Charged != 0 {
		t.Fatalf("scope %+v charged %d", s, rep.Attribution.Charged)
	}
	if lineCount(ledger) != 1 {
		t.Fatalf("report wrote the ledger: %s", readFile(t, ledger))
	}
	// no automatic settle, no answer-side flags, a wrong ledger is refused before anything closes
	if _, _, err := exec("report", "--run", runDir, "--judge-plan", jp); err == nil {
		t.Fatal("answer-side flag accepted for a synthetic run")
	}
	if _, _, err := exec("report", "--run", runDir, "--settle", "--anthropic-ledger", filepath.Join(dir, "elsewhere.jsonl")); err == nil {
		t.Fatal("settled against another ledger")
	}
	if out, _, _ := exec("report", "--run", runDir); !strings.Contains(out, `"allocation_state": "open"`) {
		t.Fatal("a refused settlement closed the allocation")
	}
	if _, _, err := exec("report", "--run", runDir, "--settle", "--ledger", g3unused); err == nil {
		t.Fatal("the G3 ledger flag was accepted for a standalone synthetic run")
	}
	for i := 0; i < 2; i++ { // explicit and idempotent
		if _, _, err := exec("report", "--run", runDir, "--settle", "--anthropic-ledger", ledger); err != nil {
			t.Fatalf("settle %d: %v", i, err)
		}
	}
	if lineCount(ledger) != 2 || strings.Count(readFile(t, ledger), `"kind":"settlement"`) != 1 {
		t.Fatalf("ledger: %s", readFile(t, ledger))
	}
	if _, err := os.Stat(g3unused); err == nil {
		t.Fatal("the G3 ledger was touched")
	}
	if out, _, _ := exec("report", "--run", runDir); !strings.Contains(out, `"allocation_state": "closed"`) {
		t.Fatal("not closed after settle")
	}
	// after the settlement nothing is sent
	posts := api.posts.Load()
	if err := synth(filepath.Join(dir, "r2.json")); err == nil || api.posts.Load() != posts {
		t.Fatalf("synthetic after settle: %v", err)
	}
}
