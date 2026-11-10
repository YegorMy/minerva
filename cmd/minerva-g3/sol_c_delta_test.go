package main

import (
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/g3/judge"
)

func TestSolCStandaloneSyntheticCanBeReportedAndSettled(t *testing.T) {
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
	jp := filepath.Join(dir, "judge.json")
	writeFile(t, jp, map[string]any{"provider": "anthropic", "base_url": api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium", "schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	pt := filepath.Join(dir, "table.json")
	if _, _, err := exec("price-table", "anthropic", "--profile", jp, "--model", "claude-haiku-5-5", "--out", pt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	runDir, ledger := filepath.Join(dir, "new-synthetic-run"), filepath.Join(dir, "anthropic.jsonl")
	if _, _, err := exec("judge", "synthetic", "--run", runDir, "--judge-profile", jp, "--price-table", pt, "--funding", "anthropic", "--anthropic-ledger", ledger, "--max-usd", "5", "--allow-hosted", "--out", filepath.Join(dir, "result.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := exec("report", "--run", runDir); err != nil {
		t.Errorf("successful standalone synthetic run cannot be reported: %v", err)
	}
	if _, _, err := exec("report", "--run", runDir, "--settle", "--ledger", filepath.Join(dir, "g3-unused.jsonl"), "--anthropic-ledger", ledger); err != nil {
		t.Errorf("cannot release its allocation through report --settle: %v", err)
	}
	if b, err := os.ReadFile(ledger); err == nil {
		t.Logf("ledger after settlement attempt: %s", b)
	}
}
