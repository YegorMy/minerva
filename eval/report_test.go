package eval

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportWritesCompleteArtifactsAndRefusesOverwrite(t *testing.T) {
	r := newReport(loadedSuite(t), "test")
	miss := false
	r.Cases = []Result{{CaseID: "B0-miss", Outcome: "measured", Metrics: Metrics{Hit: &miss}}}
	if r.Failed() {
		t.Fatal("baseline miss treated as a contract failure")
	}
	dir := filepath.Join(t.TempDir(), "report")
	if err := r.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := r.Write(dir); err == nil {
		t.Fatal("overwrote report")
	}
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest["max_tokens"] != nil || manifest["provider_usage"] != nil {
		t.Fatal("unmeasured values invented")
	}
	b, err = os.ReadFile(filepath.Join(dir, "cases.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(b)))
	lines := 0
	for scanner.Scan() {
		var result Result
		if err := json.Unmarshal(scanner.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		lines++
	}
	if scanner.Err() != nil || lines != 1 {
		t.Fatal("invalid JSONL")
	}
	b, err = os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil || !strings.Contains(string(b), "B0-miss") {
		t.Fatal("missing markdown")
	}
}
