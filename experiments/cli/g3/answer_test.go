package g3

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
)

func TestG14AnswerCommandsAreDocumentedAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "never-created")
	want := map[string][]string{
		"answer": {"answer plan", "answer seal", "answer run", "answer resume", "answer status", "--profile", "--reserve", "local", "--cap-usd", "PLAN.json", "0444", "never overwritten", "run.db", "Example", "Output", "--allow-hosted", "writes nothing"},
		"judge":  {"judge export-blind", "--key-file", "--judge-profile", "--out", "Example", "Output", "blind", "Privacy"},
		"o2":     {"o2 export", "--n", "--store", "--key-file", "Example", "Output", "support", "--policy", "--per-cell", "--core-per-cell", "--cells", "cell-quota", "structural"},
		"scope":  {"scope check", "--split-manifest", "--freeze-sha", "Example", "Output", "Privacy", "writes nothing", "arbiter_accepts", "only when > 0", "sealed arbiter (A) accept", "already accepted verdict"},
	}
	for name, words := range want {
		for _, flag := range []string{"-h", "--help"} {
			for _, extra := range [][]string{nil, {"plan"}, {"export-blind"}, {"export"}} {
				args := append(append([]string{name}, extra...), flag, "--out", missing, "--run", missing, "--key-file", missing)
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
	root, _, err := exec("--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"answer", "judge", "o2", "slice 2", "scope check"} {
		if !strings.Contains(root, w) {
			t.Errorf("root help lacks %q", w)
		}
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("help created files")
	}
	for _, bad := range [][]string{{"answer"}, {"answer", "bogus"}, {"answer", "plan", "--bogus"}, {"answer", "status"}, {"judge"}, {"judge", "export-blind"}, {"o2", "export", "extra"}} {
		out, _, err := exec(bad...)
		if err == nil || out != "" {
			t.Errorf("%v accepted or printed to stdout: %v", bad, err)
		}
	}
}

// recording is the fake generator injected for run/resume.
type recording struct {
	mu     sync.Mutex
	inputs []string
	p      runner.Profile
}

func (r *recording) Profile() runner.Profile { return r.p }
func (r *recording) Generate(ctx context.Context, req runner.Request) runner.Completion {
	r.mu.Lock()
	r.inputs = append(r.inputs, req.Instructions+"\n"+req.Input)
	r.mu.Unlock()
	one, in, out := int64(1), int64(900), int64(60)
	return runner.Completion{Status: runner.StatusOK, Content: []byte(`{"answer":"fake answer","abstained":false,"citations":["c001"]}`),
		Usage: runner.Usage{AdapterAttempts: 1, ProviderRequests: &one, InputTokens: &in, OutputTokens: &out}}
}

func answerSettings() map[string]any {
	return map[string]any{"provider": "openai-compatible", "base_url": "http://127.0.0.1:1/v1", "model": "fake-luna", "model_revision": "r1",
		"max_output_tokens": 16000, "schema_mode": "native", "reasoning_effort": "high"}
}

func reserveDoc(t *testing.T, p runner.Profile) map[string]any {
	return map[string]any{"version": "price-table/1", "entries": []any{map[string]any{
		"runner_profile_id": model.RunnerProfileDigest(p), "mode": "rates",
		"rates":   map[string]any{"input": 100_000_000_000, "output": 400_000_000_000, "cache_read": 100_000_000_000, "cache_write": 100_000_000_000},
		"reserve": map[string]any{"pico_per_call": 14_000_000_000, "applies_when": map[string]any{"max_input_bytes": 65536 + 4096, "max_output_tokens": 16000}}}}}
}

func TestG14FakeEndToEndAnswerAndBlindExport(t *testing.T) {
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

	profFile, resFile := filepath.Join(dir, "luna-high.json"), filepath.Join(dir, "answer-reserve.json")
	writeFile(t, profFile, answerSettings())
	sb, _ := os.ReadFile(profFile)
	prof, err := profileFromSettings(sb)
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	writeFile(t, resFile, reserveDoc(t, prof))
	suiteArgs := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA)}
	planArgs := append(append([]string{}, suiteArgs...), "--identity", idList, "--run", runDir, "--profile", profFile, "--reserve", resFile)

	// preflight writes nothing
	before := listFiles(t, runDir)
	out, _, err := exec(append([]string{"answer", "plan"}, planArgs...)...)
	var pf struct {
		Tasks        int   `json:"tasks"`
		Dispatchable int   `json:"dispatchable"`
		Worst        int64 `json:"worst_case_pico"`
		Cap          int64 `json:"stage_cap_pico"`
	}
	if err != nil || json.Unmarshal([]byte(out), &pf) != nil || pf.Tasks != 30 || pf.Dispatchable != 30 || pf.Worst != 30*2*14_000_000_000 || pf.Cap != 3_000_000_000_000 {
		t.Fatalf("answer plan %q %v", out, err)
	}
	if after := listFiles(t, runDir); after != before {
		t.Fatalf("answer plan wrote files:\n%s\n---\n%s", before, after)
	}

	// seal: atomic, sealed plan and local budget
	sealArgs := append([]string{"answer", "seal"}, planArgs...)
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

	// run with the fake generator
	rec := &recording{p: prof}
	old := newAnswerBackend
	newAnswerBackend = func([]byte, bool) (runner.Backend, error) { return rec, nil }
	defer func() { newAnswerBackend = old }()
	runArgs := append(append([]string{}, suiteArgs...), "--run", runDir, "--profile", profFile, "--reserve", resFile)
	out, stderr, err := exec(append([]string{"answer", "run"}, runArgs...)...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	var rep struct {
		Total    int `json:"total"`
		Accepted int `json:"accepted"`
		Calls    int `json:"calls"`
	}
	if json.Unmarshal([]byte(out), &rep) != nil || rep.Total != 30 || rep.Accepted != 30 || len(rec.inputs) != 30 {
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
	if _, _, err := exec(append([]string{"answer", "resume"}, runArgs...)...); err != nil || len(rec.inputs) != 30 {
		t.Fatalf("resume called the runner again: %v (%d calls)", err, len(rec.inputs))
	}
	out, _, err = exec("answer", "status", "--run", runDir)
	if err != nil || !strings.Contains(out, `"accepted": 30`) {
		t.Fatalf("status %q %v", out, err)
	}

	// blind export
	keyFile, jprof, outDir := filepath.Join(dir, "blind.key"), filepath.Join(dir, "haiku.json"), filepath.Join(dir, "judge-out")
	writeFile(t, jprof, map[string]any{"provider": "claude-cli", "note": "synthetic judge profile bytes"})
	bargs := append(append([]string{"judge", "export-blind"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--create-key", "--out", outDir)
	out, _, err = exec(bargs...)
	if err != nil {
		t.Fatalf("export-blind: %v", err)
	}
	if !strings.Contains(out, "judge_plan_id") || strings.Contains(out, "fake answer") {
		t.Fatalf("export summary %q", out)
	}
	pk, err := os.ReadFile(filepath.Join(outDir, "blind-packets.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(pk)), "\n")
	if len(lines) != 30 {
		t.Fatalf("%d blind packets", len(lines))
	}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil || len(m) != 8 {
			t.Fatalf("packet %q", l)
		}
		delete(m, "blind_id") // a random hex id may contain any hex-looking word
		body, _ := json.Marshal(m)
		for _, leak := range []string{"hybrid", "terra", "raw", "c001", "citation", "attempt", "task", "run"} {
			if strings.Contains(strings.ToLower(string(body)), leak) {
				t.Fatalf("blind packet leaks %q: %s", leak, l)
			}
		}
	}
	if st, err := os.Stat(keyFile); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "private", "JUDGE-PLAN.json")); err != nil {
		t.Fatalf("private judge plan: %v", err)
	}
	if _, _, err := exec(bargs...); err == nil {
		t.Fatal("blind export overwrote an existing output")
	}

	// O2 export: fixed gold support from the store, never from citations
	o2Out := filepath.Join(dir, "o2-out")
	o2args := append(append([]string{"o2", "export"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--store", rawSrc.Dir, "--space", g3fx.Space, "--n", "6", "--out", o2Out)
	if out, stderr, err := exec(o2args...); err != nil {
		t.Fatalf("o2 export: %v\n%s\n%s", err, out, stderr)
	}
	ob, err := os.ReadFile(filepath.Join(o2Out, "o2-packets.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(ob), "\n"); n != 6 {
		t.Fatalf("%d O2 packets", n)
	}
	if !strings.Contains(string(ob), "зелёный чай") {
		t.Fatal("O2 support text for the item with real support is missing")
	}
	if _, err := os.Stat(filepath.Join(o2Out, "private", "O2-SAMPLE.json")); err != nil {
		t.Fatalf("sealed sample manifest: %v", err)
	}
	// a second export with the same key reproduces the same blind ids
	outDir2 := filepath.Join(dir, "judge-out-2")
	b2 := append(append([]string{"judge", "export-blind"}, suiteArgs...), "--run", runDir, "--judge-profile", jprof, "--key-file", keyFile, "--out", outDir2)
	if _, _, err := exec(b2...); err != nil {
		t.Fatalf("second export: %v", err)
	}
	pk2, _ := os.ReadFile(filepath.Join(outDir2, "blind-packets.jsonl"))
	if !bytes.Equal(pk, pk2) {
		t.Fatal("same run, same key, different blind export")
	}
}

func TestG14AnswerRunRefusesHostedEndpointsWithoutTheFlag(t *testing.T) {
	// the default builder, not the fake: a hosted settings file must be refused before any call
	hosted := answerSettings()
	hosted["base_url"] = "https://api.example.invalid/v1"
	hosted["api_key_env"] = "G3_TEST_KEY_NOT_SET"
	b, _ := json.Marshal(hosted)
	if _, err := newAnswerBackend(b, false); err == nil {
		t.Fatal("hosted endpoint accepted without --allow-hosted")
	}
	if _, err := profileFromSettings(b); err != nil {
		t.Fatalf("a profile must be derivable without a key or a network: %v", err)
	}
}

func listFiles(t *testing.T, dir string) string {
	t.Helper()
	var sb strings.Builder
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		st, _ := d.Info()
		sb.WriteString(p + " " + st.Mode().String() + "\n")
		return nil
	})
	return sb.String()
}

// indexAndRetrieveAll indexes and retrieves all five cal cells of the synthetic suite (the
// denominator equals the questions present) and returns the comma-separated identity files.
func indexAndRetrieveAll(t *testing.T, dir string, common func(cmd, storeDir, cell string) []string, extFile string, rawSrc *g3fx.Source, runDir string) string {
	t.Helper()
	var ids []string
	for i, cell := range []string{"raw", "memory:terra", "memory:luna", "hybrid:terra", "hybrid:luna"} {
		src := rawSrc
		if cell != "raw" {
			src = g3fx.NewSource(t, g3fx.DemoConvs())
			src.Remember(t, g3fx.Beliefs(src, fmt.Sprintf("fx%d", i))...)
		}
		idf := filepath.Join(dir, fmt.Sprintf("identity-%d.json", i))
		args := common("index", src.Dir, cell)
		if cell != "raw" {
			args = append(args, "--extraction", extFile)
		}
		if _, stderr, err := exec(append(args, "--out", idf)...); err != nil {
			t.Fatalf("index %s: %v\n%s", cell, err, stderr)
		}
		if _, stderr, err := exec(append(common("retrieve", src.Dir, cell), "--identity", idf, "--run", runDir)...); err != nil {
			t.Fatalf("retrieve %s: %v\n%s", cell, err, stderr)
		}
		ids = append(ids, idf)
	}
	return strings.Join(ids, ",")
}

func TestRetiredFinancialFlagsRefuseBeforeIO(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	for _, cmd := range [][]string{{"answer", "plan"}, {"answer", "seal"}, {"answer", "run"}, {"answer", "resume"}, {"judge", "run"}, {"judge", "resume"}, {"judge", "synthetic"}, {"report"}} {
		flags := []string{"--ledger"}
		switch cmd[0] {
		case "answer":
			flags = append(flags, "--total-cap-usd")
		case "judge":
			flags = append(flags, "--funding", "--anthropic-ledger")
		case "report":
			flags = append(flags, "--settle", "--anthropic-ledger")
		}
		for _, flag := range flags {
			out, _, e := exec(append(append([]string{}, cmd...), flag, missing)...)
			if e == nil || out != "" || !strings.Contains(e.Error(), "flag provided but not defined") {
				t.Fatalf("%v %s: %s %v", cmd, flag, out, e)
			}
		}
	}
	if _, e := os.Stat(missing); !os.IsNotExist(e) {
		t.Fatal("retired flag wrote files")
	}
}
