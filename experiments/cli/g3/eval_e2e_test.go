package g3

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/g3fx"
	"aluna/minerva/runner"
)

// The same fake end to end for the EVAL split: its own answer and judge scopes, the judge cap sealed from the
// scheduled tasks, O2 policy v2, FP coverage in the calibration, report and settle of both scopes.
func TestEvalSplitFakeEndToEndWithItsOwnScopesPolicyV2AndSettle(t *testing.T) {
	dir := t.TempDir()
	emb, rr := embedServer(t), rerankServer(t)
	embCfg, rrCfg := filepath.Join(dir, "emb.json"), filepath.Join(dir, "rr.json")
	writeFile(t, embCfg, map[string]any{"provider": "openai-compatible", "base_url": emb.URL + "/v1", "model": "m", "model_revision": "r", "dimensions": 8, "normalized": true, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	writeFile(t, rrCfg, map[string]any{"provider": "omlx", "base_url": rr.URL + "/v1", "model": "m", "model_revision": "r;omlx:0.7.2", "tokenizer": "t",
		"tokenizer_revision": "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "tokenizer_limit": 8192, "max_pair_tokens": 8192})
	rawSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	var convIDs []string
	for _, id := range rawSrc.ConvID {
		convIDs = append(convIDs, id)
	}
	items := g3fx.DefaultItems()
	sp := rawSrc.Span("m1")
	for i := range items {
		items[i].Support = [][]g3fx.SupportSpan{}
		if items[i].Answerability == "answerable" {
			items[i].Support = [][]g3fx.SupportSpan{{{EventID: sp.EventID, Revision: sp.Revision, PartIndex: sp.PartIndex, Start: sp.Start, End: sp.End, PartSHA256: string(ident.HashBytes([]byte(rawSrc.Text["m1"])))}}}
		}
	}
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Split: "eval", Conversations: convIDs, Items: items})
	extFile := filepath.Join(dir, "extraction.json")
	writeFile(t, extFile, map[string]any{"config_id": "cfg-terra", "job_id": "job-1", "report_sha256": strings.Repeat("ab", 32), "holes": 0, "plan_unknown": false})
	common := func(cmd, storeDir, cell string) []string {
		return []string{cmd, "--root", fx.Root, "--split", "eval", "--freeze-sha", string(fx.FreezeSHA), "--store", storeDir, "--space", g3fx.Space,
			"--cell", cell, "--embedding", embCfg, "--reranker", rrCfg}
	}
	runDir := filepath.Join(dir, "run")
	idList := indexAndRetrieveAll(t, dir, common, extFile, rawSrc, runDir)
	profFile, resFile, ledger := filepath.Join(dir, "luna-high.json"), filepath.Join(dir, "answer-reserve.json"), filepath.Join(dir, "ledger.jsonl")
	writeFile(t, profFile, answerSettings())
	sb, _ := os.ReadFile(profFile)
	prof, err := profileFromSettings(sb)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, resFile, reserveDoc(t, prof))
	suiteArgs := []string{"--root", fx.Root, "--split", "eval", "--freeze-sha", string(fx.FreezeSHA)}
	planArgs := append(append([]string{}, suiteArgs...), "--identity", idList, "--run", runDir, "--profile", profFile, "--reserve", resFile)
	if _, _, err := exec(append(append([]string{"answer", "seal"}, planArgs...), "--ledger", ledger)...); err != nil {
		t.Fatal(err)
	}
	rec := &recording{p: prof}
	oldA := newAnswerBackend
	newAnswerBackend = func([]byte, bool) (runner.Backend, error) { return rec, nil }
	defer func() { newAnswerBackend = oldA }()
	runArgs := append(append([]string{}, suiteArgs...), "--run", runDir, "--profile", profFile, "--reserve", resFile, "--ledger", ledger)
	if _, stderr, err := exec(append([]string{"answer", "run"}, runArgs...)...); err != nil {
		t.Fatalf("answer run: %v %s", err, stderr)
	}

	keyFile, jprof, o2Out := filepath.Join(dir, "blind.key"), filepath.Join(dir, "haiku.json"), filepath.Join(dir, "o2-out")
	writeFile(t, jprof, map[string]any{"provider": "claude-cli", "note": "synthetic judge profile bytes"})
	if _, _, err := exec(append(append([]string{"judge", "export-blind"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--create-key", "--out", filepath.Join(dir, "blind-out"))...); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := exec(append(append([]string{"o2", "export"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--store", rawSrc.Dir, "--space", g3fx.Space, "--policy", "cell-quota", "--per-cell", "6", "--core-per-cell", "4", "--out", o2Out)...); err != nil {
		t.Fatalf("o2: %v %s %s", err, out, stderr)
	}
	jplan := filepath.Join(o2Out, "private", "JUDGE-PLAN.json")

	fj := &fakeJudgeBackend{}
	oldJ := newJudgeBackend
	newJudgeBackend = func([]byte, bool) (runner.Backend, error) { return fj, nil }
	defer func() { newJudgeBackend = oldJ }()
	jargs := append(append([]string{}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--ledger", ledger)
	// the answer ledger holds one allocation; a judge run without a ledger is refused before any call
	if _, _, err := exec(append(append([]string{"judge", "run"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile)...); err == nil || fj.n() != 0 {
		t.Fatalf("judge run without a ledger: %v (%d calls)", err, fj.n())
	}
	out, stderr, err := exec(append([]string{"judge", "run"}, jargs...)...)
	if err != nil {
		t.Fatalf("judge run: %v\n%s", err, stderr)
	}
	var st struct {
		Total int `json:"total"`
		Yes   int `json:"yes"`
		No    int `json:"no"`
		Calls int `json:"calls"`
	}
	if json.Unmarshal([]byte(out), &st) != nil || st.Total != 30 || st.Yes+st.No != 30 || st.Calls != 30 || fj.n() != 30 {
		t.Fatalf("judge run %q calls %d", out, fj.n())
	}
	for _, leak := range []string{"fake answer", "Какой", g3fx.SentinelGold, "hybrid"} {
		if strings.Contains(out+stderr, leak) {
			t.Fatalf("judge output leaks %q", leak)
		}
	}
	if countLines(t, ledger, `"kind":"allocation"`) != 2 {
		t.Fatalf("ledger: answer and judge allocations expected")
	}
	if _, _, err := exec(append([]string{"judge", "resume"}, jargs...)...); err != nil || fj.n() != 30 {
		t.Fatalf("resume: %v (%d calls)", err, fj.n())
	}
	out, _, err = exec("judge", "status", "--run", runDir, "--judge-plan", jplan)
	if err != nil || !strings.Contains(out, `"total": 30`) {
		t.Fatalf("status %q %v", out, err)
	}

	// the scopes: eval answer + eval judge, cap 3 x 30 scheduled; no cal scope anywhere
	led := readFile(t, ledger)
	for _, w := range []string{`"budget_scope":"g3-eval-answer"`, `"budget_scope":"g3-eval-judge"`} {
		if !strings.Contains(led, w) {
			t.Fatalf("ledger lacks %s: %s", w, led)
		}
	}
	if strings.Contains(led, "g3-cal-") {
		t.Fatalf("a cal scope in the eval ledger: %s", led)
	}
	var sealed struct {
		O2 struct {
			PolicyVersion int                        `json:"PolicyVersion"`
			Requested     int                        `json:"Requested"`
			Selected      []struct{ BlindID string } `json:"Selected"`
		} `json:"O2"`
		Scheduled int `json:"Scheduled"`
	}
	jb, _ := os.ReadFile(jplan)
	if json.Unmarshal(jb, &sealed) != nil || sealed.Scheduled != 30 || sealed.O2.PolicyVersion != 2 || len(sealed.O2.Selected) != 30 {
		t.Fatalf("sealed plan: %+v", sealed)
	}
	statusOut, _, _ := exec("judge", "status", "--run", runDir, "--judge-plan", jplan)
	if !strings.Contains(statusOut, `"calls_cap": 90`) {
		t.Fatalf("judge cap is not 3 x scheduled: %s", statusOut)
	}
	// calibrate with every packet labelled yes: FP coverage is reported and says "not tested"
	o2b, _ := os.ReadFile(filepath.Join(o2Out, "o2-packets.jsonl"))
	var labels bytes.Buffer
	for _, l := range strings.Split(strings.TrimSpace(string(o2b)), "\n") {
		var p struct {
			Blind string `json:"blind_id"`
		}
		_ = json.Unmarshal([]byte(l), &p)
		labels.WriteString(`{"blind_id":"` + p.Blind + `","label":"yes"}` + "\n")
	}
	lf, synf, calf := filepath.Join(dir, "owner.jsonl"), filepath.Join(dir, "synthetic.json"), filepath.Join(dir, "calibration.json")
	os.WriteFile(lf, labels.Bytes(), 0o600)
	os.WriteFile(synf, []byte(`{"run":true,"total":8,"passed":8}`), 0o600)
	out, _, err = exec(append(append([]string{"calibrate"}, suiteArgs...), "--run", runDir, "--judge-plan", jplan, "--owner-labels", lf, "--synthetic", synf, "--out", calf)...)
	var cal struct {
		FP *struct {
			Substantive int    `json:"substantive"`
			Tested      bool   `json:"tested"`
			Note        string `json:"note"`
		} `json:"fp_coverage"`
	}
	if err != nil || json.Unmarshal([]byte(out), &cal) != nil || cal.FP == nil || cal.FP.Tested || cal.FP.Substantive == 0 || !strings.Contains(cal.FP.Note, "not tested") {
		t.Fatalf("calibrate %q %v", out, err)
	}
	// report sees both eval scopes; settle closes exactly those two, once
	out, _, err = exec("report", "--run", runDir, "--judge-plan", jplan, "--calibration", calf)
	if err != nil || !strings.Contains(out, `"scope": "g3-eval-judge"`) || !strings.Contains(out, `"scope": "g3-eval-answer"`) {
		t.Fatalf("report %q %v", out, err)
	}
	for i := 0; i < 2; i++ {
		if _, _, err := exec("report", "--run", runDir, "--judge-plan", jplan, "--calibration", calf, "--settle", "--ledger", ledger); err != nil {
			t.Fatalf("settle %d: %v", i, err)
		}
	}
	if countLines(t, ledger, `"kind":"settlement"`) != 2 {
		t.Fatalf("settlement lines: %d", countLines(t, ledger, `"kind":"settlement"`))
	}
}
