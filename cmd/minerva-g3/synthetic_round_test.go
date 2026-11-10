package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/g3/judge"
)

// judge synthetic --round temporal-v3: the second synthetic round (scope g3-cal-judge-synth-r2) in
// its own run directory and the same Anthropic ledger. Without --round nothing changes.

type roundCLI struct {
	t          *testing.T
	dir        string
	jp, pt     string
	ledger     string
	api        *fakeMessagesAPI
	run1, run2 string
}

func newRoundCLI(t *testing.T) *roundCLI {
	t.Helper()
	r := &roundCLI{t: t, dir: t.TempDir()}
	r.api = newFakeMessagesAPI(t)
	cases, _ := judge.SyntheticCases()
	expect := map[string]string{}
	for _, c := range cases {
		expect[c.Packet.BlindID] = c.Expected
	}
	r.api.verdict = func(blind string) string { return expect[blind] }
	r.jp, r.pt = filepath.Join(r.dir, "judge.json"), filepath.Join(r.dir, "table.json")
	writeFile(t, r.jp, map[string]any{"provider": "anthropic", "base_url": r.api.srv.URL, "model": "claude-haiku-5-5", "reasoning_effort": "medium", "schema_mode": "native", "max_output_tokens": 8192, "api_key_env": "MINERVA_ANTHROPIC_API_KEY"})
	if _, _, err := exec("price-table", "anthropic", "--profile", r.jp, "--model", "claude-haiku-5-5", "--out", r.pt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINERVA_ANTHROPIC_API_KEY", fakeKey)
	r.ledger = filepath.Join(r.dir, "anthropic.jsonl")
	r.run1, r.run2 = filepath.Join(r.dir, "run-1"), filepath.Join(r.dir, "run-2")
	return r
}

func (r *roundCLI) synth(run, out string, extra ...string) error {
	args := append([]string{"judge", "synthetic", "--run", run, "--judge-profile", r.jp, "--price-table", r.pt, "--funding", "anthropic", "--anthropic-ledger", r.ledger,
		"--max-usd", "5", "--allow-hosted", "--concurrency", "1", "--out", out}, extra...)
	_, _, err := exec(args...)
	return err
}

func (r *roundCLI) scopeState(run string) (scope, state string) {
	r.t.Helper()
	out, _, err := exec("report", "--run", run)
	var rep struct {
		Scopes []struct {
			Scope string `json:"scope"`
			State string `json:"allocation_state"`
			Calls int    `json:"calls"`
			Cap   int    `json:"calls_cap"`
		} `json:"scopes"`
	}
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || len(rep.Scopes) != 1 {
		r.t.Fatalf("report %s: %q %v", run, out, err)
	}
	return rep.Scopes[0].Scope, rep.Scopes[0].State
}

func TestJudgeSyntheticRoundTemporalV3EndToEndReportAndIndependentSettlement(t *testing.T) {
	r := newRoundCLI(t)
	if err := r.synth(r.run1, filepath.Join(r.dir, "r1.json")); err != nil {
		t.Fatal(err)
	}
	if err := r.synth(r.run2, filepath.Join(r.dir, "r2.json"), "--round", "temporal-v3"); err != nil {
		t.Fatalf("round temporal-v3: %v", err)
	}
	if sc, st := r.scopeState(r.run1); sc != "g3-cal-judge-synth" || st != "open" {
		t.Fatalf("run-1: %s %s", sc, st)
	}
	if sc, st := r.scopeState(r.run2); sc != "g3-cal-judge-synth-r2" || st != "open" {
		t.Fatalf("run-2: %s %s", sc, st)
	}
	led := readFile(t, r.ledger)
	if strings.Count(led, `"kind":"allocation"`) != 2 {
		t.Fatalf("ledger: %s", led)
	}
	// the result file keeps the JSON shape of the legacy round: no scope member
	a, _ := os.ReadFile(filepath.Join(r.dir, "r1.json"))
	b, _ := os.ReadFile(filepath.Join(r.dir, "r2.json"))
	var ma, mb map[string]any
	if json.Unmarshal(a, &ma) != nil || json.Unmarshal(b, &mb) != nil || len(ma) != len(mb) {
		t.Fatalf("result shapes differ: %s / %s", a, b)
	}
	if _, has := mb["scope"]; has {
		t.Error("the result carries a scope member")
	}
	// settling run-1 does not touch run-2, and the other way round
	if _, _, err := exec("report", "--run", r.run1, "--settle", "--anthropic-ledger", r.ledger); err != nil {
		t.Fatal(err)
	}
	if _, st := r.scopeState(r.run1); st != "closed" {
		t.Fatal("run-1 not closed")
	}
	if _, st := r.scopeState(r.run2); st != "open" {
		t.Fatal("settling run-1 closed run-2")
	}
	if _, _, err := exec("report", "--run", r.run2, "--settle", "--anthropic-ledger", r.ledger); err != nil {
		t.Fatal(err)
	}
	if _, st := r.scopeState(r.run2); st != "closed" {
		t.Fatal("run-2 not closed")
	}
	if strings.Count(readFile(t, r.ledger), `"kind":"settlement"`) != 2 {
		t.Fatalf("ledger: %s", readFile(t, r.ledger))
	}
}

func TestJudgeSyntheticRoundIsValidatedAndBoundToItsRunDir(t *testing.T) {
	r := newRoundCLI(t)
	// an unknown round is a usage error before the ledger, the run dir or a request
	if err := r.synth(r.run1, filepath.Join(r.dir, "x.json"), "--round", "temporal-v4"); err == nil {
		t.Fatal("unknown round accepted")
	}
	if _, err := os.Stat(r.ledger); err == nil {
		t.Fatal("an unknown round wrote the ledger")
	}
	if _, err := os.Stat(r.run1); err == nil {
		t.Fatal("an unknown round created the run dir")
	}
	if r.api.posts.Load() != 0 {
		t.Fatalf("%d requests", r.api.posts.Load())
	}
	// the run dir of one round refuses the other round
	if err := r.synth(r.run1, filepath.Join(r.dir, "r1.json")); err != nil {
		t.Fatal(err)
	}
	posts, ledger := r.api.posts.Load(), readFile(t, r.ledger)
	if err := r.synth(r.run1, filepath.Join(r.dir, "wrong.json"), "--round", "temporal-v3"); err == nil {
		t.Fatal("the legacy run dir accepted round temporal-v3")
	}
	if r.api.posts.Load() != posts || readFile(t, r.ledger) != ledger {
		t.Fatal("a wrong round sent a request or wrote the ledger")
	}
	if sc, _ := r.scopeState(r.run1); sc != "g3-cal-judge-synth" {
		t.Fatalf("scope %s", sc)
	}
}

func TestJudgeSyntheticHelpDocumentsTheRound(t *testing.T) {
	for _, args := range [][]string{{"judge", "--help"}, {"judge", "synthetic", "--help"}, {"--help"}} {
		out, _, err := exec(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if args[0] == "--help" {
			continue
		}
		for _, w := range []string{"--round", "temporal-v3", "g3-cal-judge-synth-r2", "48", "shared cap of 60 calls", "at most two judge versions", "no database or ledger write, no key lookup and no provider call"} {
			if !strings.Contains(out, w) {
				t.Errorf("%v help lacks %q", args, w)
			}
		}
		for _, w := range []string{"60 = two judge versions", "before anything is read"} {
			if strings.Contains(out, w) {
				t.Errorf("%v help still says %q", args, w)
			}
		}
	}
}
