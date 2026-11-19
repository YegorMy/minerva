package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/model"
	"aluna/minerva/ownerclient"
)

// The wire protocol returns scores indexed by document and accounts XLM-R pair tokens.
func localReranker(t *testing.T, e *evEnv) (string, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string
			Documents []string
		}
		if r.URL.Path != "/rerank" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Documents) == 0 {
			http.Error(w, "invalid", 400)
			return
		}
		var results []map[string]any
		for i := range req.Documents {
			results = append(results, map[string]any{"index": i, "relevance_score": 1.0 / float64(i+1)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "results": results, "usage": map[string]int{"total_tokens": 8 * len(results)}})
	}))
	t.Cleanup(server.Close)
	raw, err := os.ReadFile("../../testdata/rerank/bge-reranker-omlx.example.json")
	if err != nil {
		t.Fatal(err)
	}
	return e.config(strings.Replace(string(raw), "http://127.0.0.1:3999/v1", server.URL, 1)), server
}

func TestSemanticOwnerDefaultAndFailure(t *testing.T) {
	e := newEvEnv(t)
	embCfg := e.config(localCfg(embedServer(t, new(atomic.Int64)).URL))
	cfg, server := localReranker(t, e)
	rawCfg, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg = e.config(strings.Replace(string(rawCfg), "{", `{"candidates_per_route":20,`, 1))
	emb, err := loadLoopbackEmbedder(embCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.run("evidence", "build", "--space", "personal", "--embedding-config", embCfg, "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	args := []string{"evidence", "search", "--space", "personal", "--query", "зимородок", "--strategy", "auto-v1"}
	check := func(status, detail string) {
		t.Helper()
		raw, _, err := e.run(args...)
		var out searchOutput
		if err != nil || json.Unmarshal([]byte(raw), &out) != nil || out.Status != status || out.Coverage.Strategy != model.StrategyRerankV1 || out.Coverage.Rerank == nil || out.Coverage.Rerank.Detail != detail {
			t.Fatalf("result %s, %v", raw, err)
		}
		if status == "matches" && out.Coverage.Rerank.PoolCap != 40 {
			t.Fatal("configured candidate pool", raw)
		}
		if (status == "matches") != (len(out.Hits) > 0) {
			t.Fatalf("unexpected hits %s", raw)
		}
	}
	check("route_unavailable", "reranker_unconfigured")
	o := commandOptions{rerankConfig: cfg, embeddingConfig: embCfg}
	opts, err := serveOptions(o, emb)
	if err != nil {
		t.Fatal(err)
	}
	startTestOwner(t, e, nil, nil, opts...)
	client, err := ownerclient.Open(t.Context(), e.data)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	got, err := client.SearchEvidence(t.Context(), model.SearchEvidenceRequest{SpaceID: "personal", Query: "зимородок", MaxItems: 1, MaxTokens: 1500})
	if err != nil || got.Status != "matches" || len(got.Hits) != 1 || len(got.Hits[0].Spans) == 0 || got.Hits[0].Spans[0].Text == "" || got.Hits[0].Spans[0].EventID == "" || got.Coverage.Strategy != model.StrategyRerankV1 {
		t.Fatal(got, err)
	}
	sp := got.Hits[0].Spans[0]
	if sp.OccurredAt == nil || sp.SourceTime == nil || sp.OccurredAt.Format(time.RFC3339) != sp.SourceTime.At || sp.SourceTime.Precision != model.SourceTimeInstant {
		t.Fatal(sp)
	}

	check("matches", "")
	// This owner inherited its adapters without advertising an explicit config file.
	if raw, _, err := e.run(append(args, "--rerank-config", cfg)...); err == nil || raw != "" {
		t.Fatalf("config mismatch accepted: %v", err)
	}
	server.Close()
	check("route_failed", "reranker_failed")
}

func TestRerankRefusesHostedEvenWithAllowHosted(t *testing.T) {
	e := newEvEnv(t)
	raw, err := os.ReadFile("../../testdata/rerank/bge-reranker-omlx.example.json")
	if err != nil {
		t.Fatal(err)
	}
	remote := e.config(strings.Replace(string(raw), "127.0.0.1", "remote.example", 1))
	for _, name := range []string{"owner", "serve", "evidence search", "memory recall"} {
		args := strings.Fields(name)
		switch name {
		case "serve":
			args = append(args, "--stdio", "--allow-hosted")
		case "evidence search":
			args = append(args, "--space", "personal", "--query", "x", "--allow-hosted")
		case "memory recall":
			args = append(args, "--request", toolRequest(t, e.dir, model.RecallRequest{SpaceID: "personal", Queries: []string{"x"}}), "--allow-hosted")
		}
		var out, diag bytes.Buffer
		err := execute(append(append([]string{"--data", e.dir + "/missing"}, args...), "--rerank-config", remote), &out, &diag)
		if err == nil || !strings.Contains(err.Error(), "loopback") || out.Len() > 0 {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
