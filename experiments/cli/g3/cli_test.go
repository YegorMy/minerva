package g3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/YegorMy/minerva/experiments/g3/g3fx"
)

func exec(args ...string) (string, string, error) {
	var out, errb bytes.Buffer
	err := run(context.Background(), args, &out, &errb)
	return out.String(), errb.String(), err
}

func TestG14HelpIsDocumentedAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "never-created")
	cases := map[string][]string{
		"root":      nil,
		"index":     {"index"},
		"retrieve":  {"retrieve"},
		"preflight": {"preflight"},
		"plan":      {"plan"},
	}
	want := map[string][]string{
		"root":      {"index", "retrieve", "preflight", "plan", "Privacy", "Exit status"},
		"index":     {"--root", "--split", "--freeze-sha", "--store", "--space", "--cell", "--embedding", "--reranker", "--extraction", "--out", "Example", "Output", "never overwritten", "loopback"},
		"retrieve":  {"--identity", "--run", "Example", "Output", "Privacy", "0600"},
		"preflight": {"--identity", "Example", "Output", "writes nothing"},
		"plan":      {"--out", "Example", "Output", "0444", "never overwritten"},
	}
	for name, base := range cases {
		for _, flag := range []string{"-h", "--help"} {
			args := append(append([]string{}, base...), flag)
			if name != "root" {
				args = append(args, "--out", missing, "--run", missing, "--store", missing)
			}
			out, stderr, err := exec(args...)
			if err != nil || out == "" || stderr != "" {
				t.Fatalf("%s %s: err=%v out=%d stderr=%q", name, flag, err, len(out), stderr)
			}
			for _, w := range want[name] {
				if !strings.Contains(out, w) {
					t.Errorf("%s %s help lacks %q", name, flag, w)
				}
			}
		}
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("help created files")
	}
	for _, bad := range [][]string{nil, {"bogus"}, {"index", "--bogus"}, {"retrieve"}, {"plan", "extra-positional"}, {"index", "--split"}} {
		out, _, err := exec(bad...)
		if len(bad) == 0 {
			if err != nil {
				t.Errorf("no args should print help, got %v", err)
			}
			continue
		}
		if err == nil || out != "" {
			t.Errorf("%v accepted or printed to stdout: %v", bad, err)
		}
	}
}

// ---- loopback fakes ----

func bow(text string, dims int) []float64 {
	v := make([]float64, dims)
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(words) == 0 {
		words = []string{text}
	}
	for _, w := range words {
		h := sha256.Sum256([]byte(w))
		v[int(binary.LittleEndian.Uint32(h[:4]))%dims]++
	}
	var n float64
	for _, x := range v {
		n += x * x
	}
	for i := range v {
		v[i] /= math.Sqrt(n)
	}
	return v
}

func embedServer(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		var data []map[string]any
		for i, in := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": bow(in, 8)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "m", "usage": map[string]any{"prompt_tokens": len(req.Input)}})
	}))
	t.Cleanup(s.Close)
	return s
}

func rerankServer(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		total := 0
		var res []map[string]any
		for i, d := range req.Documents {
			total += len(req.Query) + len(d) + 4
			var dot float64
			qv, dv := bow(req.Query, 8), bow(d, 8)
			for k := range qv {
				dot += qv[k] * dv[k]
			}
			res = append(res, map[string]any{"index": i, "relevance_score": dot})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "m", "results": res, "usage": map[string]any{"total_tokens": total}})
	}))
	t.Cleanup(s.Close)
	return s
}

func writeFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestG14FakeEndToEndIndexRetrievePlan(t *testing.T) {
	dir := t.TempDir()
	emb, rr := embedServer(t), rerankServer(t)
	embCfg, rrCfg := filepath.Join(dir, "emb.json"), filepath.Join(dir, "rr.json")
	writeFile(t, embCfg, map[string]any{"provider": "openai-compatible", "base_url": emb.URL + "/v1", "model": "m", "model_revision": "r", "dimensions": 8, "normalized": true, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	writeFile(t, rrCfg, map[string]any{"provider": "omlx", "base_url": rr.URL + "/v1", "model": "m", "model_revision": "r;omlx:0.7.2", "tokenizer": "t",
		"tokenizer_revision": "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "tokenizer_limit": 8192, "max_pair_tokens": 8192})

	rawSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	memSrc := g3fx.NewSource(t, g3fx.DemoConvs())
	memSrc.Remember(t, g3fx.Beliefs(memSrc, "terra")...)
	var convIDs []string
	for _, id := range rawSrc.ConvID {
		convIDs = append(convIDs, id)
	}
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: convIDs})
	extFile := filepath.Join(dir, "extraction.json")
	writeFile(t, extFile, map[string]any{"config_id": "cfg-terra", "job_id": "job-1", "report_sha256": strings.Repeat("ab", 32), "holes": 1, "plan_unknown": false})

	common := func(cmd, storeDir, cell string) []string {
		return []string{cmd, "--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", storeDir, "--space", g3fx.Space,
			"--cell", cell, "--embedding", embCfg, "--reranker", rrCfg}
	}
	rawID, memID := filepath.Join(dir, "raw.identity.json"), filepath.Join(dir, "hybrid.identity.json")
	out, stderr, err := exec(append(common("index", rawSrc.Dir, "raw"), "--out", rawID)...)
	if err != nil {
		t.Fatalf("index raw: %v\n%s", err, stderr)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("stdout is not JSON: %q", out)
	}
	if _, _, err := exec(append(common("index", memSrc.Dir, "hybrid:terra"), "--extraction", extFile, "--out", memID)...); err != nil {
		t.Fatalf("index hybrid: %v", err)
	}
	// collision: the identity file is sealed
	before, _ := os.ReadFile(rawID)
	if _, _, err := exec(append(common("index", rawSrc.Dir, "raw"), "--out", rawID)...); err == nil {
		t.Fatal("identity overwritten")
	}
	if after, _ := os.ReadFile(rawID); !bytes.Equal(before, after) {
		t.Fatal("identity file changed")
	}
	// raw refuses an extraction file
	if _, _, err := exec(append(common("index", rawSrc.Dir, "raw"), "--extraction", extFile, "--out", filepath.Join(dir, "x.json"))...); err == nil {
		t.Fatal("raw accepted extraction")
	}

	runDir := filepath.Join(dir, "run")
	for _, c := range []struct{ store, cell, id string }{{rawSrc.Dir, "raw", rawID}, {memSrc.Dir, "hybrid:terra", memID}} {
		out, stderr, err := exec(append(common("retrieve", c.store, c.cell), "--identity", c.id, "--run", runDir)...)
		if err != nil {
			t.Fatalf("retrieve %s: %v\n%s", c.cell, err, stderr)
		}
		var sum struct {
			Questions int            `json:"questions"`
			Failed    int            `json:"failed"`
			Reasons   map[string]int `json:"reasons"`
		}
		if err := json.Unmarshal([]byte(out), &sum); err != nil || sum.Questions != 6 || sum.Failed != 0 {
			t.Fatalf("retrieve summary %q %v", out, err)
		}
		for _, leak := range []string{"Какой", "зимородок", g3fx.SentinelGold, g3fx.SentinelCase} {
			if strings.Contains(out+stderr, leak) {
				t.Fatalf("output leaks %q", leak)
			}
		}
	}
	// stage files exist, private
	var staged int
	_ = filepath.WalkDir(runDir, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			staged++
			if st, _ := d.Info(); st.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s is not private: %v", p, st.Mode())
			}
		}
		return nil
	})
	if staged < 12 {
		t.Fatalf("expected retrieval stage files, found %d", staged)
	}
	// a second retrieve into the same run must not overwrite
	if _, _, err := exec(append(common("retrieve", rawSrc.Dir, "raw"), "--identity", rawID, "--run", runDir)...); err == nil {
		t.Fatal("retrieval records overwritten")
	}

	idArgs := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--identity", rawID + "," + memID}
	out, _, err = exec(append([]string{"preflight"}, idArgs...)...)
	var pf struct {
		Tasks int `json:"tasks"`
		Cells int `json:"cells"`
	}
	if err != nil || json.Unmarshal([]byte(out), &pf) != nil || pf.Tasks != 12 || pf.Cells != 2 {
		t.Fatalf("preflight %q %v", out, err)
	}
	planFile := filepath.Join(dir, "PLAN-RETRIEVAL.json")
	if _, _, err := exec(append(append([]string{"plan"}, idArgs...), "--out", planFile)...); err != nil {
		t.Fatalf("plan: %v", err)
	}
	st, err := os.Stat(planFile)
	if err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("plan mode %v %v", st, err)
	}
	planBytes, _ := os.ReadFile(planFile)
	for _, leak := range []string{"Какой", g3fx.SentinelGold, g3fx.SentinelCase, "user_fact", "-Q-"} {
		if strings.Contains(string(planBytes), leak) {
			t.Fatalf("plan leaks %q", leak)
		}
	}
	if _, _, err := exec(append(append([]string{"plan"}, idArgs...), "--out", planFile)...); err == nil {
		t.Fatal("plan overwritten")
	}
	if after, _ := os.ReadFile(planFile); !bytes.Equal(planBytes, after) {
		t.Fatal("plan changed")
	}
}

func TestG14HostedEndpointsAndBadScopeAreRefusedBeforeWork(t *testing.T) {
	dir := t.TempDir()
	hosted := filepath.Join(dir, "hosted.json")
	writeFile(t, hosted, map[string]any{"provider": "openai-compatible", "base_url": "https://api.example.invalid/v1", "model": "m", "model_revision": "r", "dimensions": 8, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	src := g3fx.NewSource(t, g3fx.DemoConvs())
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: []string{"nope"}})
	args := []string{"index", "--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", src.Dir, "--space", g3fx.Space, "--cell", "raw",
		"--embedding", hosted, "--reranker", hosted, "--out", filepath.Join(dir, "id.json")}
	if _, _, err := exec(args...); err == nil {
		t.Fatal("hosted endpoint accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "id.json")); err == nil {
		t.Fatal("artifact written on failure")
	}
}
