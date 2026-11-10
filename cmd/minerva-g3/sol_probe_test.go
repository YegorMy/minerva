package main

import (
	"aluna/minerva"
	"aluna/minerva/experiments/g3/g3fx"
	"aluna/minerva/experiments/g3/suite"
	"aluna/minerva/model"
	"aluna/minerva/runner"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSolForeignGoldAndSupport(t *testing.T) {
	dir := t.TempDir()
	emb, rr := embedServer(t), rerankServer(t)
	embCfg, rrCfg := filepath.Join(dir, "emb.json"), filepath.Join(dir, "rr.json")
	writeFile(t, embCfg, map[string]any{"provider": "openai-compatible", "base_url": emb.URL + "/v1", "model": "m", "model_revision": "r", "dimensions": 8, "normalized": true, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	writeFile(t, rrCfg, map[string]any{"provider": "omlx", "base_url": rr.URL + "/v1", "model": "m", "model_revision": "r;omlx:0.7.2", "tokenizer": "t",
		"tokenizer_revision": "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "tokenizer_limit": 8192, "max_pair_tokens": 8192})

	rawSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	memSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	memSrc.Remember(t, g3fx.Beliefs(memSrc, "fx")...)
	var convIDs []string
	for _, id := range rawSrc.ConvID {
		convIDs = append(convIDs, id)
	}
	items := g3fx.DefaultItems()
	sp := rawSrc.Span("m1")
	for i := range items {
		items[i].Support = [][]g3fx.SupportSpan{}
		if items[i].Answerability == "answerable" {
			items[i].Support = [][]g3fx.SupportSpan{{{EventID: sp.EventID, Revision: sp.Revision, PartIndex: sp.PartIndex, Start: sp.Start, End: sp.End}}}
		}
	}
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convIDs, Items: items})
	extFile := filepath.Join(dir, "extraction.json")
	writeFile(t, extFile, map[string]any{"config_id": "cfg-terra", "job_id": "job-1", "report_sha256": strings.Repeat("ab", 32), "holes": 0, "plan_unknown": false})
	common := func(cmd, storeDir, cell string) []string {
		return []string{cmd, "--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", storeDir, "--space", g3fx.Space,
			"--cell", cell, "--embedding", embCfg, "--reranker", rrCfg}
	}
	rawID, memID := filepath.Join(dir, "raw.identity.json"), filepath.Join(dir, "hybrid.identity.json")
	if _, stderr, err := exec(append(common("index", rawSrc.Dir, "raw"), "--out", rawID)...); err != nil {
		t.Fatalf("index raw: %v\n%s", err, stderr)
	}
	if _, stderr, err := exec(append(common("index", memSrc.Dir, "hybrid:terra"), "--extraction", extFile, "--out", memID)...); err != nil {
		t.Fatalf("index hybrid: %v\n%s", err, stderr)
	}
	runDir := filepath.Join(dir, "run")
	for _, c := range []struct{ store, cell, id string }{{rawSrc.Dir, "raw", rawID}, {memSrc.Dir, "hybrid:terra", memID}} {
		if _, stderr, err := exec(append(common("retrieve", c.store, c.cell), "--identity", c.id, "--run", runDir)...); err != nil {
			t.Fatalf("retrieve %s: %v\n%s", c.cell, err, stderr)
		}
	}

	profFile, resFile, ledger := filepath.Join(dir, "luna-high.json"), filepath.Join(dir, "answer-reserve.json"), filepath.Join(dir, "ledger.jsonl")
	writeFile(t, profFile, answerSettings())
	sb, _ := os.ReadFile(profFile)
	prof, err := profileFromSettings(sb)
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	writeFile(t, resFile, reserveDoc(t, prof))
	suiteArgs := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA)}
	planArgs := append(append([]string{}, suiteArgs...), "--identity", rawID+","+memID, "--run", runDir, "--profile", profFile, "--reserve", resFile, "--smoke")

	// preflight writes nothing
	before := listFiles(t, runDir)
	out, _, err := exec(append([]string{"answer", "plan"}, planArgs...)...)
	var pf struct {
		Tasks        int   `json:"tasks"`
		Dispatchable int   `json:"dispatchable"`
		Worst        int64 `json:"worst_case_pico"`
		Cap          int64 `json:"stage_cap_pico"`
	}
	if err != nil || json.Unmarshal([]byte(out), &pf) != nil || pf.Tasks != 12 || pf.Dispatchable != 12 || pf.Worst != 12*2*14_000_000_000 || pf.Cap != 3_000_000_000_000 {
		t.Fatalf("answer plan %q %v", out, err)
	}
	if after := listFiles(t, runDir); after != before {
		t.Fatalf("answer plan wrote files:\n%s\n---\n%s", before, after)
	}

	// seal: atomic, sealed, one allocation line
	sealArgs := append(append([]string{"answer", "seal"}, planArgs...), "--ledger", ledger)
	out, _, err = exec(sealArgs...)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	for _, leak := range []string{"Какой", "зимородок", g3fx.SentinelGold, g3fx.SentinelCase, "user_fact", "-Q-"} {
		if strings.Contains(out, leak) {
			t.Fatalf("seal output leaks %q", leak)
		}
	}
	st, err := os.Stat(filepath.Join(runDir, "PLAN.json"))
	if err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("PLAN.json %v %v", st, err)
	}
	planBytes, _ := os.ReadFile(filepath.Join(runDir, "PLAN.json"))
	if _, _, err := exec(sealArgs...); err == nil {
		t.Fatal("seal overwrote a sealed plan")
	}
	if after, _ := os.ReadFile(filepath.Join(runDir, "PLAN.json")); !bytes.Equal(planBytes, after) {
		t.Fatal("PLAN.json changed")
	}
	if lb, _ := os.ReadFile(ledger); strings.Count(string(lb), "\n") != 1 || !strings.Contains(string(lb), `"kind":"allocation"`) {
		t.Fatalf("aggregate ledger: %q", lb)
	}

	// run with the fake generator
	rec := &recording{p: prof}
	old := newAnswerBackend
	newAnswerBackend = func([]byte, bool) (runner.Backend, error) { return rec, nil }
	defer func() { newAnswerBackend = old }()
	runArgs := append(append([]string{}, suiteArgs...), "--run", runDir, "--profile", profFile, "--reserve", resFile, "--ledger", ledger)
	out, stderr, err := exec(append([]string{"answer", "run"}, runArgs...)...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	var rep struct {
		Total    int `json:"total"`
		Accepted int `json:"accepted"`
		Calls    int `json:"calls"`
	}
	if json.Unmarshal([]byte(out), &rep) != nil || rep.Total != 12 || rep.Accepted != 12 || len(rec.inputs) != 12 {
		t.Fatalf("run report %q calls %d", out, len(rec.inputs))
	}
	for _, in := range rec.inputs {
		for _, leak := range []string{g3fx.SentinelGold, g3fx.SentinelCase, "user_fact", "-Q-", "hybrid", "terra", "raw/", "absent_"} {
			if strings.Contains(in, leak) {
				t.Fatalf("model input leaks %q", leak)
			}
		}
	}
	for _, leak := range []string{"Какой", "fake answer", g3fx.SentinelGold} {
		if strings.Contains(out+stderr, leak) {
			t.Fatalf("run output leaks %q", leak)
		}
	}
	if _, _, err := exec(append([]string{"answer", "resume"}, runArgs...)...); err != nil || len(rec.inputs) != 12 {
		t.Fatalf("resume called the runner again: %v (%d calls)", err, len(rec.inputs))
	}
	out, _, err = exec("answer", "status", "--run", runDir)
	if err != nil || !strings.Contains(out, `"accepted": 12`) {
		t.Fatalf("status %q %v", out, err)
	}

	// A different VALID frozen suite reuses q001..q006; it must not bind to these answers.
	foreignItems := g3fx.DefaultItems()
	for i := range foreignItems {
		foreignItems[i].Query = "FOREIGN query"
		foreignItems[i].Required = []string{"FOREIGN gold"}
	}
	foreign := g3fx.WriteSuite(t, g3fx.SuiteOpts{Items: foreignItems, Conversations: convIDs})
	keyFile, jprof := filepath.Join(dir, "blind.key"), filepath.Join(dir, "haiku.json")
	writeFile(t, jprof, map[string]any{"provider": "claude-cli", "note": "synthetic"})
	_, _, err = exec("judge", "export-blind", "--root", foreign.Root, "--split", "cal", "--freeze-sha", string(foreign.FreezeSHA), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--create-key", "--out", filepath.Join(dir, "foreign-export"))
	if err == nil {
		t.Error("foreign valid suite/gold exported against old AnswerPlanID")
	}
	// The fixture's frozen part digest is intentionally synthetic: OpenSpan must reject it.
	l, err := suite.Open(context.Background(), fx.Root, "cal", fx.FreezeSHA)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := minerva.Open(context.Background(), rawSrc.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	for _, q := range l.Questions() {
		g, _ := l.Gold(q.ID)
		if len(g.SupportGroups) == 0 || len(g.SupportGroups[0]) == 0 {
			continue
		}
		ref := g.SupportGroups[0][0].Ref
		_, strictErr := svc.OpenSpan(context.Background(), model.Auth{Principal: "g3-reader", Spaces: []string{g3fx.Space}}, ref)
		if strictErr == nil {
			t.Fatal("probe setup requires mismatching pinned part hash")
		}
		texts, err := supportFrom(context.Background(), svc, g3fx.Space, l)(q.ID)
		if err == nil {
			t.Errorf("O2 ignored frozen source hash: got %d support groups", len(texts))
		}
		break
	}
}
