package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/experiments/longmemeval/pilotrun"
)

func TestJudgeV2HelpAndUsageDoNoIO(t *testing.T) {
	loadV2Env = func(string) (*pilotrun.Env, error) { t.Fatal("env loaded"); return nil, nil }
	for _, a := range [][]string{{"judge-v2", "--help"}, {"judge-v2", "run", "--help"}, {"judge-v2", "snapshot", "-h"}} {
		var b bytes.Buffer
		if err := run(context.Background(), a, &b); err != nil || !strings.Contains(b.String(), "judge-v2 preflight") {
			t.Fatalf("%v: %v", a, err)
		}
	}
	var b bytes.Buffer
	if err := run(context.Background(), []string{"--help"}, &b); err != nil || !strings.Contains(b.String(), "judge-v2") {
		t.Fatal("root help must mention judge-v2")
	}
	bad := [][]string{
		{"judge-v2"}, {"judge-v2", "bogus", "--root", "x"}, {"judge-v2", "run"}, {"judge-v2", "run", "--root", "x", "--nope"},
		{"judge-v2", "run", "--root", "x", "extra"}, {"judge-v2", "preflight", "--root", "x", "--resume"},
		{"judge-v2", "report", "--root", "x", "--config", "c"}, {"judge-v2", "snapshot", "--root", "x"},
		{"judge-v2", "snapshot", "--root", "x", "--parent", "p"}, {"judge-v2", "snapshot", "--root", "x", "--config", "c"},
		{"judge-v2", "run", "--root", "x", "--parent", "p"},
	}
	for _, a := range bad {
		if err := run(context.Background(), a, &b); !errors.Is(err, errUsage) {
			t.Fatalf("%v: want usage error, got %v", a, err)
		}
	}
}

func TestJudgeV2CommandsOnEmptyRootFailBeforeAnyEnvLoad(t *testing.T) {
	loadV2Env = func(string) (*pilotrun.Env, error) { t.Fatal("env loaded"); return nil, nil }
	root := t.TempDir()
	for _, sub := range []string{"preflight", "run", "report"} {
		var b bytes.Buffer
		if err := run(context.Background(), []string{"judge-v2", sub, "--root", root}, &b); err == nil || errors.Is(err, errUsage) {
			t.Fatalf("%s on an unsnapshotted root: %v", sub, err)
		}
		if b.Len() != 0 {
			t.Fatal("output before the refusal")
		}
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal("a refused command wrote into the root")
	}
}

func TestJudgeV2SnapshotParentMustBeConfigRunRoot(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	loadV2Env = func(string) (*pilotrun.Env, error) { return &pilotrun.Env{RunRoot: t.TempDir()}, nil }
	root := filepath.Join(t.TempDir(), "v2")
	err := run(context.Background(), []string{"judge-v2", "snapshot", "--config", cfg, "--parent", t.TempDir(), "--root", root}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "run_root") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatal("root created on refusal")
	}
}

func TestJudgeV2MarkdownCoversBothPhasesAndFlips(t *testing.T) {
	r := &pilotrun.V2Report{Label: pilot.JudgeLabel, Denominator: 250, Eligible: 240, YesToNo: []string{"a"}, NoToYes: []string{"b", "c"},
		Transitions: map[string]map[string]int{"no": {"yes": 2}, "yes": {"no": 1}},
		OldFailures: []pilotrun.V2Row{{Key: "k1", Old: "budget_stopped", New: "yes"}}, DiagnosticCounts: map[string]int{"explanation_long": 3},
		Accounting: pilotrun.V2Accounting{ParentStage: "judge", ParentCalls: 240, V2Stage: "judge-v2", V2Calls: 240, V2CallCap: 300, TotalJudgeCalls: 480, SubscriptionUSD: "unknown"}}
	md := v2Markdown(r)
	for _, want := range []string{"Denominator 250", "no -> yes: 2", "yes -> no: 1", "yes to no: 1", "no to yes: 2", "Old judge failures", "k1: old budget_stopped, new yes", "total judge calls: 480", "explanation_long: 3"} {
		if !strings.Contains(md, want) {
			t.Fatalf("missing %q in\n%s", want, md)
		}
	}
	dir := filepath.Join(t.TempDir(), "report")
	if err := writeV2Report(dir, r); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"report.json", "report.md"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
}
