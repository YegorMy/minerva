package g3

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/g3fx"
	"aluna/minerva/runner"
)

func TestG14Slice3CommandsAreDocumentedAndReadOnly(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "never-created")
	want := map[string][]string{
		"judge":     {"judge run", "judge resume", "judge status", "--ledger", "705", "Example", "Output", "Privacy", "g3-eval-judge", "scheduled"},
		"calibrate": {"--owner-labels", "--synthetic", "--sonnet-labels", "Sonnet", "exploratory", "Example", "Output", "Privacy", "fp_coverage"},
		"compare":   {"--calibration", "--judge-plan", "47", "Example", "Output", "Privacy", "different"},
		"report":    {"--settle", "--ledger", "idempotent", "Example", "Output", "Privacy", "resume"},
	}
	for name, words := range want {
		for _, flag := range []string{"-h", "--help"} {
			for _, extra := range [][]string{nil, {"run"}, {"status"}} {
				args := append(append([]string{name}, extra...), flag, "--out", missing, "--run", missing, "--ledger", missing, "--judge-plan", missing)
				out, stderr, err := exec(args...)
				if err != nil || out == "" || stderr != "" {
					t.Fatalf("%v: err=%v out=%d stderr=%q", args, err, len(out), stderr)
				}
				for _, w := range words {
					if !strings.Contains(out, w) {
						t.Errorf("%s %s help lacks %q", name, flag, w)
					}
				}
			}
		}
	}
	root, _, _ := exec("--help")
	for _, w := range []string{"calibrate", "compare", "report", "judge run", "slice 3"} {
		if !strings.Contains(root, w) {
			t.Errorf("root help lacks %q", w)
		}
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("help created files")
	}
	for _, bad := range [][]string{{"judge", "run"}, {"judge", "status"}, {"calibrate"}, {"compare"}, {"report"}, {"report", "--bogus"}, {"compare", "extra"}, {"judge", "bogus"}} {
		out, _, err := exec(bad...)
		if err == nil || out != "" {
			t.Errorf("%v accepted or printed to stdout: %v", bad, err)
		}
	}
}

type fakeJudgeBackend struct {
	mu    sync.Mutex
	calls int
}

func (f *fakeJudgeBackend) Profile() runner.Profile {
	return runner.Profile{Kind: "claude-cli", Model: "haiku", ModelRevision: "r1", MaxOutputTokens: 4096, JSONSchemaMode: runner.SchemaModePrompt,
		SchemaFraming: runner.SchemaFramingVersion, AdapterVersion: "fake/1"}
}

func (f *fakeJudgeBackend) Generate(ctx context.Context, req runner.Request) runner.Completion {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	var m struct {
		Blind string `json:"blind_id"`
	}
	_ = json.Unmarshal([]byte(req.Input), &m)
	v := "yes"
	if m.Blind[len(m.Blind)-1] >= '8' {
		v = "no"
	}
	one := int64(1)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"explanation":"synthetic","verdict":"` + v + `"}`),
		Usage: runner.Usage{AdapterAttempts: 1, ProviderRequests: &one}}
}

func (f *fakeJudgeBackend) n() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func countLines(t *testing.T, path string, sub string) int {
	t.Helper()
	b, _ := os.ReadFile(path)
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// Fake end to end: synthetic suite -> five cells -> answers (fake) -> blind export and O2 ->
// judge (fake) -> calibrate -> compare -> report --settle. Nothing leaves the process.
func TestG14Slice3FakeEndToEndThroughCompareAndSettle(t *testing.T) {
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
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convIDs, Items: items})
	extFile := filepath.Join(dir, "extraction.json")
	writeFile(t, extFile, map[string]any{"config_id": "cfg-terra", "job_id": "job-1", "report_sha256": strings.Repeat("ab", 32), "holes": 0, "plan_unknown": false})
	common := func(cmd, storeDir, cell string) []string {
		return []string{cmd, "--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", storeDir, "--space", g3fx.Space,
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
	suiteArgs := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA)}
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
	if out, stderr, err := exec(append(append([]string{"o2", "export"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--store", rawSrc.Dir, "--space", g3fx.Space, "--n", "6", "--out", o2Out)...); err != nil {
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

	// calibrate: six owner labels are fewer than 20 decisive ones: exploratory, never calibrated
	o2b, _ := os.ReadFile(filepath.Join(o2Out, "o2-packets.jsonl"))
	var labels, sonnet bytes.Buffer
	for _, l := range strings.Split(strings.TrimSpace(string(o2b)), "\n") {
		var p struct {
			Blind string `json:"blind_id"`
		}
		_ = json.Unmarshal([]byte(l), &p)
		labels.WriteString(`{"blind_id":"` + p.Blind + `","label":"yes"}` + "\n")
		sonnet.WriteString(`{"blind_id":"` + p.Blind + `","label":"yes"}` + "\n")
	}
	lf, sf, synf, calf := filepath.Join(dir, "owner.jsonl"), filepath.Join(dir, "sonnet.jsonl"), filepath.Join(dir, "synthetic.json"), filepath.Join(dir, "calibration.json")
	os.WriteFile(lf, labels.Bytes(), 0o600)
	os.WriteFile(sf, sonnet.Bytes(), 0o600)
	os.WriteFile(synf, []byte(`{"run":true,"total":8,"passed":8}`), 0o600)
	cargs := append(append([]string{"calibrate"}, suiteArgs...), "--run", runDir, "--judge-plan", jplan, "--owner-labels", lf, "--sonnet-labels", sf, "--synthetic", synf, "--out", calf)
	out, _, err = exec(cargs...)
	var cal struct {
		Status        string `json:"status"`
		OwnerDecisive int    `json:"owner_decisive"`
		SonnetAgree   int    `json:"sonnet_agree"`
		OwnerAgree    int    `json:"owner_agree"`
	}
	if err != nil || json.Unmarshal([]byte(out), &cal) != nil || cal.Status != "exploratory" || cal.OwnerDecisive != 6 || cal.SonnetAgree != cal.OwnerAgree {
		t.Fatalf("calibrate %q %v", out, err)
	}
	if _, _, err := exec(cargs...); err == nil {
		t.Fatal("calibration output overwritten")
	}

	cmpArgs := append(append([]string{"compare"}, suiteArgs...), "--run", runDir, "--judge-plan", jplan, "--calibration", calf)
	out, _, err = exec(cmpArgs...)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	var rep struct {
		TotalTasks int `json:"total_tasks"`
		Cells      []struct {
			Scheduled int `json:"scheduled"`
			Valid     int `json:"valid"`
			Correct   int `json:"correct"`
		} `json:"cells"`
		Selection struct {
			Status     string `json:"status"`
			Calibrated bool   `json:"calibrated"`
		} `json:"selection"`
	}
	if json.Unmarshal([]byte(out), &rep) != nil || rep.TotalTasks != 30 || len(rep.Cells) != 5 || rep.Selection.Status != "Exploratory" || rep.Selection.Calibrated {
		t.Fatalf("compare %q", out)
	}
	for _, c := range rep.Cells {
		if c.Scheduled != 6 || c.Valid != 6 {
			t.Fatalf("cell %+v", c)
		}
	}
	for _, leak := range []string{"fake answer", "Какой", g3fx.SentinelGold} {
		if strings.Contains(out, leak) {
			t.Fatalf("compare leaks %q", leak)
		}
	}
	// a comparison whose calibration belongs to another final judge is refused
	otherProf := filepath.Join(dir, "haiku2.json")
	writeFile(t, otherProf, map[string]any{"provider": "claude-cli", "note": "an amended judge"})
	o2b2 := filepath.Join(dir, "o2-out-2")
	if _, _, err := exec(append(append([]string{"o2", "export"}, suiteArgs...), "--run", runDir, "--judge-profile", otherProf, "--key-file", keyFile, "--store", rawSrc.Dir, "--space", g3fx.Space, "--n", "6", "--out", o2b2)...); err != nil {
		t.Fatal(err)
	}
	bad := append(append([]string{"compare"}, suiteArgs...), "--run", runDir, "--judge-plan", filepath.Join(o2b2, "private", "JUDGE-PLAN.json"), "--calibration", calf)
	if out, _, err := exec(bad...); err == nil || out != "" {
		t.Fatalf("different final judges compared: %v", err)
	}

	// report is read-only; --settle closes the allocations once
	lines := countLines(t, ledger, "")
	repArgs := []string{"report", "--run", runDir, "--judge-plan", jplan, "--calibration", calf}
	out, _, err = exec(repArgs...)
	if err != nil || !strings.Contains(out, `"allocation_state": "open"`) || countLines(t, ledger, "") != lines {
		t.Fatalf("report %q %v", out, err)
	}
	settle := append(append([]string{}, repArgs...), "--settle", "--ledger", ledger)
	if _, _, err := exec(settle...); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if countLines(t, ledger, `"kind":"settlement"`) != 2 {
		t.Fatalf("settlement lines: %d", countLines(t, ledger, `"kind":"settlement"`))
	}
	out, _, err = exec(settle...)
	if err != nil || countLines(t, ledger, `"kind":"settlement"`) != 2 || !strings.Contains(out, `"allocation_state": "closed"`) {
		t.Fatalf("second settle: %v %q", err, out)
	}
	// after settle nothing is sent again
	calls, acalls := fj.n(), len(rec.inputs)
	if _, _, err := exec(append([]string{"judge", "resume"}, jargs...)...); err == nil || fj.n() != calls {
		t.Fatalf("judge resume after settle: %v", err)
	}
	if _, _, err := exec(append([]string{"answer", "resume"}, runArgs...)...); err == nil || len(rec.inputs) != acalls {
		t.Fatalf("answer resume after settle: %v", err)
	}
}
