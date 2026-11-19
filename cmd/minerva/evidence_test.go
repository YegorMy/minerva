package main

import (
	"aluna/minerva/embed/config"
	"aluna/minerva/model"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const evConv = `[{"conversation_id":"conv-ev","title":"t","current_node":"n2","mapping":{
"root":{"id":"root","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":10,"content":{"content_type":"text","parts":["вопрос про зимородок на реке"]}},"parent":"root","children":["n2"]},
"n2":{"id":"n2","message":{"id":"m2","author":{"role":"assistant"},"create_time":11,"content":{"content_type":"text","parts":["ответ про погоду"]}},"parent":"n1","children":[]}}}]`

type evEnv struct {
	t    *testing.T
	dir  string
	data string
}

func newEvEnv(t *testing.T) *evEnv {
	t.Helper()
	dir := t.TempDir()
	export := filepath.Join(dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(export, "conversations.json"), []byte(evConv), 0600); err != nil {
		t.Fatal(err)
	}
	e := &evEnv{t: t, dir: dir, data: filepath.Join(dir, "data")}
	if _, _, err := e.run("import", "--provider", "chatgpt", "--path", export, "--origin", "web", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *evEnv) run(args ...string) (string, string, error) {
	var out, errOut bytes.Buffer
	err := execute(append([]string{"--data", e.data}, args...), &out, &errOut)
	return out.String(), errOut.String(), err
}

func (e *evEnv) config(body string) string {
	p := filepath.Join(e.dir, fmt.Sprintf("cfg-%d.json", len(body)))
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func embedServer(t *testing.T, hits *atomic.Int64) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, "bad", 400)
			return
		}
		var data []string
		for i, in := range req.Input {
			n := len([]rune(in))
			data = append(data, fmt.Sprintf(`{"index":%d,"embedding":[%d,%d,1,0]}`, i, n%7+1, n%3+1))
		}
		fmt.Fprintf(w, `{"data":[%s],"model":"m","usage":{"prompt_tokens":%d,"total_tokens":%d}}`, strings.Join(data, ","), len(req.Input), len(req.Input))
	}))
	t.Cleanup(s.Close)
	return s
}

func localCfg(url string) string {
	return fmt.Sprintf(`{"provider":"openai-compatible","base_url":"%s/v1","model":"m","model_revision":"rev","dimensions":4,"normalized":false,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000}`, url)
}

type searchResp struct {
	Status   string `json:"status"`
	Coverage struct {
		Strategy string `json:"strategy"`
		Routes   []struct{ Name, Status, Detail string }
	} `json:"coverage"`
	Hits []struct {
		Rank  int `json:"rank"`
		Spans []struct {
			EventID string `json:"event_id"`
			Text    string `json:"text"`
		} `json:"spans"`
	} `json:"hits"`
}

func (r searchResp) route(name string) string {
	for _, x := range r.Coverage.Routes {
		if x.Name == name {
			return x.Status
		}
	}
	return "absent"
}

func decodeSearch(t *testing.T, s string) searchResp {
	t.Helper()
	var r searchResp
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return r
}

func TestEvidenceLexicalBuildAndSearch(t *testing.T) {
	e := newEvEnv(t)
	out, errOut, err := e.run("evidence", "build", "--space", "personal", "--progress", "always")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut, "evidence:") || strings.Contains(out, "evidence:") {
		t.Fatalf("progress must be on stderr only: %q", errOut)
	}
	var rec buildReceipt
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Space != "personal" || rec.Manifest.Schema != model.ChunkManifestStreamSchema || len(rec.Manifest.SHA256) != 64 || rec.Manifest.Chunks < 1 || len(rec.Generations) != 1 {
		t.Fatalf("receipt %+v", rec)
	}
	g := rec.Generations[0]
	if g.Kind != "lexical" || g.State != "ready" || g.GenerationID == "" || g.Usage != nil {
		t.Fatalf("generation %+v", g)
	}
	out, _, err = e.run("evidence", "search", "--space", "personal", "--query", "зимородок", "--strategy", "hybrid-rrf-v1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "зимородок") {
		t.Fatalf("refs-only output leaked text: %s", out)
	}
	r := decodeSearch(t, out)
	if r.Status != "matches" || len(r.Hits) == 0 || r.Coverage.Strategy != "hybrid-rrf-v1" {
		t.Fatalf("search %+v", r)
	}
	out, _, err = e.run("evidence", "search", "--space", "personal", "--query", "зимородок", "--strategy", "hybrid-rrf-v1", "--quotes")
	if err != nil {
		t.Fatal(err)
	}
	r = decodeSearch(t, out)
	if len(r.Hits) == 0 || !strings.Contains(r.Hits[0].Spans[0].Text, "зимородок") {
		t.Fatalf("quotes missing: %s", out)
	}
}

func TestEvidenceVectorBuildAndSearch(t *testing.T) {
	e := newEvEnv(t)
	var hits atomic.Int64
	srv := embedServer(t, &hits)
	cfg := e.config(localCfg(srv.URL))
	out, _, err := e.run("evidence", "build", "--space", "personal", "--embedding-config", cfg, "--progress", "never")
	if err != nil {
		t.Fatal(err)
	}
	var rec buildReceipt
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Generations) != 2 || rec.Generations[1].Kind != "vector" || rec.Generations[1].State != "ready" {
		t.Fatalf("receipt %s", out)
	}
	u := rec.Generations[1].Usage
	if u == nil || u.Calls == nil || *u.Calls < 1 || u.InputTokens == nil || *u.InputTokens < 1 || hits.Load() < 1 {
		t.Fatalf("usage %+v hits %d", u, hits.Load())
	}
	if rec.Generations[1].Vectors == nil || *rec.Generations[1].Vectors < 1 {
		t.Fatalf("vectors %s", out)
	}
	out, _, err = e.run("evidence", "search", "--space", "personal", "--query", "зимородок", "--strategy", "dense-only-v1", "--embedding-config", cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := decodeSearch(t, out)
	if r.Coverage.Strategy != "dense-only-v1" || r.route("vector") != "ok" {
		t.Fatalf("coverage %s", out)
	}
	// Without the config the vector route is unavailable; no lexical fallback.
	out, _, err = e.run("evidence", "search", "--space", "personal", "--query", "зимородок", "--strategy", "dense-only-v1")
	if err != nil {
		t.Fatal(err)
	}
	r = decodeSearch(t, out)
	if r.Coverage.Strategy != "dense-only-v1" || r.route("vector") == "ok" || r.route("lexical") == "ok" {
		t.Fatalf("expected honest unavailable vector route without fallback: %s", out)
	}
}

func TestEvidenceHostedRefusedBeforeDataDir(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0600)
		return p
	}
	remote := write("remote.json", `{"provider":"openai-compatible","base_url":"https://embeddings.example.com/v1","model":"m","model_revision":"r","dimensions":4,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000}`)
	voy := write("voyage.json", `{"provider":"voyage","model":"voyage-4","dimensions":1024,"api_key_env":"VOYAGEAI_API_KEY"}`)
	t.Setenv("VOYAGEAI_API_KEY", "sk-secret-value")
	for _, sub := range [][]string{{"build", "--space", "s"}, {"search", "--space", "s", "--query", "q"}} {
		for _, cfg := range []string{remote, voy} {
			data := filepath.Join(dir, "must-not-exist")
			var out, errOut bytes.Buffer
			err := execute(append(append([]string{"--data", data, "evidence"}, sub...), "--embedding-config", cfg), &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), "--allow-hosted") {
				t.Fatalf("%v %s: %v", sub[0], cfg, err)
			}
			if strings.Contains(err.Error()+errOut.String(), "embeddings.example.com") || strings.Contains(err.Error(), "sk-secret") {
				t.Fatal("error echoed endpoint or secret")
			}
			if _, e := os.Stat(data); !os.IsNotExist(e) {
				t.Fatalf("refusal touched data dir: %v", e)
			}
		}
	}
}

func TestEvidenceBadInvocationsAndConfigs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0600)
		return p
	}
	good := `"provider":"openai-compatible","base_url":"http://127.0.0.1:1/v1","model":"m","model_revision":"r","dimensions":4,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000`
	cases := map[string][]string{
		"unknown flag":   {"build", "--space", "s", "--bogus"},
		"missing space":  {"build"},
		"missing query":  {"search", "--space", "s"},
		"bad strategy":   {"search", "--space", "s", "--query", "q", "--strategy", "nope"},
		"max items":      {"search", "--space", "s", "--query", "q", "--max-items", "101"},
		"bad progress":   {"build", "--space", "s", "--progress", "x"},
		"unknown subcmd": {"frobnicate"},
		"missing config": {"build", "--space", "s", "--embedding-config", filepath.Join(dir, "nope.json")},
		"malformed":      {"build", "--space", "s", "--embedding-config", write("m.json", `{"provider":`)},
		"unknown field":  {"build", "--space", "s", "--embedding-config", write("u.json", `{`+good+`,"api_key":"SECRETVALUE"}`)},
		"trailing":       {"build", "--space", "s", "--embedding-config", write("t.json", `{`+good+`} {}`)},
		"bad env name":   {"build", "--space", "s", "--embedding-config", write("e.json", `{`+good+`,"api_key_env":"sk-SECRETVALUE123"}`)},
		"bad provider":   {"build", "--space", "s", "--embedding-config", write("p.json", `{"provider":"x"}`)},
		"voyage extra":   {"build", "--space", "s", "--allow-hosted", "--embedding-config", write("v.json", `{"provider":"voyage","model":"voyage-4","dimensions":4,"base_url":"http://127.0.0.1/v1"}`)},
		"url creds":      {"build", "--space", "s", "--embedding-config", write("c.json", `{"provider":"openai-compatible","base_url":"http://user:SECRETVALUE@127.0.0.1/v1","model":"m","model_revision":"r","dimensions":4,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000}`)},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			data := filepath.Join(dir, "none-"+strings.ReplaceAll(name, " ", "_"))
			var out, errOut bytes.Buffer
			err := execute(append([]string{"--data", data, "evidence"}, args...), &out, &errOut)
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error()+errOut.String(), "SECRETVALUE") || out.Len() != 0 {
				t.Fatal("leak or stdout output")
			}
			if _, e := os.Stat(data); !os.IsNotExist(e) {
				t.Fatalf("touched data dir: %v", e)
			}
		})
	}
}

func TestShippedExampleConfigsParse(t *testing.T) {
	for _, name := range []string{"bge-m3-omlx.example.json", "voyage-4.example.json"} {
		if _, err := config.Read(filepath.Join("..", "..", "testdata", "embedding", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func genIDs(t *testing.T, out string) map[string]string {
	t.Helper()
	var rec buildReceipt
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, g := range rec.Generations {
		if g.State != "ready" {
			t.Fatalf("not ready: %s", out)
		}
		m[string(g.Kind)] = g.GenerationID
	}
	return m
}

func TestEvidenceRebuildRepeatable(t *testing.T) {
	e := newEvEnv(t)
	var hits atomic.Int64
	cfg := e.config(localCfg(embedServer(t, &hits).URL))
	build := func(args ...string) map[string]string {
		out, _, err := e.run(append([]string{"evidence", "build", "--space", "personal", "--progress", "never"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return genIDs(t, out)
	}
	a := build()
	b := build()
	if a["lexical"] != b["lexical"] {
		t.Fatal("unchanged lexical build created another generation")
	}
	c := build("--embedding-config", cfg) // lexical already active, vector new
	before := hits.Load()
	d := build("--embedding-config", cfg)
	if c["vector"] != d["vector"] || c["lexical"] != d["lexical"] || d["vector"] == "" || before == 0 || hits.Load() != before {
		t.Fatalf("ids %v %v", c, d)
	}
}

func TestEvidenceRebuildAfterReimportAndFailedVector(t *testing.T) {
	e := newEvEnv(t)
	var hits atomic.Int64
	srv := embedServer(t, &hits)
	cfg := e.config(localCfg(srv.URL))
	out, _, err := e.run("evidence", "build", "--space", "personal", "--embedding-config", cfg, "--progress", "never")
	if err != nil {
		t.Fatal(err)
	}
	var first buildReceipt
	json.Unmarshal([]byte(out), &first)
	// Extend the export and re-import.
	ext := strings.Replace(evConv, `"children":[]}}}]`, `"children":["n3"]},
"n3":{"id":"n3","message":{"id":"m3","author":{"role":"user"},"create_time":12,"content":{"content_type":"text","parts":["третий вопрос про выхухоль"]}},"parent":"n2","children":[]}}}]`, 1)
	ext = strings.Replace(ext, `"current_node":"n2"`, `"current_node":"n3"`, 1)
	export := filepath.Join(e.dir, "export2")
	os.Mkdir(export, 0700)
	os.WriteFile(filepath.Join(export, "conversations.json"), []byte(ext), 0600)
	if _, _, err := e.run("import", "--provider", "chatgpt", "--path", export, "--origin", "web", "--space", "personal", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	out, _, err = e.run("evidence", "build", "--space", "personal", "--embedding-config", cfg, "--progress", "never")
	if err != nil {
		t.Fatal(err)
	}
	var second buildReceipt
	json.Unmarshal([]byte(out), &second)
	if second.Manifest.Chunks <= first.Manifest.Chunks {
		t.Fatalf("chunks %d -> %d", first.Manifest.Chunks, second.Manifest.Chunks)
	}
	if first.Generations[1].Documents == nil || second.Generations[1].ReusedVectors == nil || *second.Generations[1].ReusedVectors != *first.Generations[1].Documents {
		t.Fatalf("expected prior chunks to be reused: %+v", second)
	}
	// The new profile needs fresh model results. A failed request preserves the active generation.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer bad.Close()
	badCfg := e.config(strings.Replace(localCfg(bad.URL), `"rev"`, `"new-revision"`, 1))
	if _, _, err := e.run("evidence", "build", "--space", "personal", "--embedding-config", badCfg, "--progress", "never"); err == nil {
		t.Fatal("expected vector build failure")
	}
	out, _, err = e.run("evidence", "search", "--space", "personal", "--query", "выхухоль", "--embedding-config", cfg, "--strategy", "dense-only-v1")
	if err != nil {
		t.Fatal(err)
	}
	r := decodeSearch(t, out)
	if r.Coverage.Strategy != "dense-only-v1" || r.route("vector") != "ok" {
		t.Fatalf("previous vector generation not searchable: %s", out)
	}
}

type fixedUsage struct{ tokens *int64 }

func (f fixedUsage) Profile() model.EmbeddingProfile { return model.EmbeddingProfile{} }
func (f fixedUsage) Embed(ctx context.Context, kind string, texts []string) ([][]float32, model.Usage, error) {
	one := int64(1)
	return nil, model.Usage{Calls: &one, InputTokens: f.tokens}, nil
}

func TestUsageEmbedderOverflowAndUnknown(t *testing.T) {
	max, neg, one := int64(math.MaxInt64), int64(-1), int64(1)
	u := newUsageEmbedder(fixedUsage{&max})
	u.Embed(context.Background(), "document", nil)
	u.Embed(context.Background(), "document", nil)
	if r := u.snapshot(); r.InputTokens != nil || r.Calls == nil || *r.Calls != 2 {
		t.Fatalf("overflow must give null tokens: %+v", r)
	}
	for _, tok := range []*int64{nil, &neg} {
		u = newUsageEmbedder(fixedUsage{tok})
		u.Embed(context.Background(), "document", nil)
		u.Embedder = fixedUsage{&one} // a later good report must not revive the total
		u.Embed(context.Background(), "document", nil)
		if u.snapshot().InputTokens != nil {
			t.Fatal("unknown total revived")
		}
	}
}
