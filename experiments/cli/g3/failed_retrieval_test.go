package g3

import (
	"github.com/YegorMy/minerva/experiments/g3/g3fx"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestFailedRetrievalIsDurable(t *testing.T) {
	dir := t.TempDir()
	emb := embedServer(t)
	rr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "synthetic reranker failure", 500) }))
	defer rr.Close()
	embCfg, rrCfg := filepath.Join(dir, "emb.json"), filepath.Join(dir, "rr.json")
	writeFile(t, embCfg, map[string]any{"provider": "openai-compatible", "base_url": emb.URL + "/v1", "model": "m", "model_revision": "r", "dimensions": 8, "normalized": true, "tokenizer": "t", "max_tokens": 8192, "max_input_runes": 4000})
	writeFile(t, rrCfg, map[string]any{"provider": "omlx", "base_url": rr.URL + "/v1", "model": "m", "model_revision": "r;omlx:0.7.2", "tokenizer": "t", "tokenizer_revision": "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", "tokenizer_limit": 8192, "max_pair_tokens": 8192})
	src := g3fx.NewSource(t, g3fx.DemoConvs())
	var ids []string
	for _, id := range src.ConvID {
		ids = append(ids, id)
	}
	fx := g3fx.WriteSuite(t, g3fx.SuiteOpts{Conversations: ids})
	common := []string{"--root", fx.Root, "--split", "cal", "--freeze-sha", string(fx.FreezeSHA), "--store", src.Dir, "--space", g3fx.Space, "--cell", "raw", "--embedding", embCfg, "--reranker", rrCfg}
	idFile := filepath.Join(dir, "identity.json")
	args := append([]string{"index"}, common...)
	args = append(args, "--out", idFile)
	if _, _, err := exec(args...); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	args = append([]string{"retrieve"}, common...)
	args = append(args, "--identity", idFile, "--run", runDir)
	out, _, err := exec(args...)
	if err == nil {
		t.Fatal("fake failures unexpectedly succeeded")
	}
	t.Logf("retrieval failed as expected: %v; summary %s", err, out)
	if _, err := os.Stat(runDir); os.IsNotExist(err) {
		t.Fatal("all retrieval failures disappeared: no run directory or durable task outcomes")
	}
}
