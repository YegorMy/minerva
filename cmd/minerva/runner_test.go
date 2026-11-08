package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func chatBody(content string) string {
	c, _ := json.Marshal(content)
	return `{"model":"served","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":` + string(c) + `}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`
}

func writeRunnerFiles(t *testing.T, baseURL, request string) (cfg, req string) {
	t.Helper()
	dir := t.TempDir()
	cfg = filepath.Join(dir, "cfg.json")
	req = filepath.Join(dir, "req.json")
	c := fmt.Sprintf(`{"provider":"openai-compatible","base_url":%q,"model":"m","model_revision":"r","max_output_tokens":50,"schema_mode":"native","token_limit_param":"max_completion_tokens","api_key_env":""}`, baseURL)
	if err := os.WriteFile(cfg, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(req, []byte(request), 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

const goodRequest = `{"task_id":"t","attempt_id":"a","instructions":"SECRET-INSTR","input":"SECRET-INPUT","schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]},"limits":{"max_output_tokens":10,"timeout_ms":5000},"labels":{"k":"v"}}`

func TestRunnerRunOK(t *testing.T) {
	var got map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, chatBody(`{ "n": 4 }`))
	}))
	defer s.Close()
	cfg, req := writeRunnerFiles(t, s.URL+"/v1", goodRequest)
	var out, errb bytes.Buffer
	if err := execute([]string{"runner", "run", "--config", cfg, "--request", req}, &out, &errb); err != nil {
		t.Fatal(err, out.String())
	}
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["status"] != "ok" || res["actual_model"] != "served" || res["content_sha256"] == "" || res["fingerprint"] == "" {
		t.Fatalf("%v", res)
	}
	if c, _ := json.Marshal(res["content"]); string(c) != `{"n":4}` {
		t.Fatalf("%s", c)
	}
	if got["max_completion_tokens"] != float64(10) || got["max_tokens"] != nil {
		t.Fatalf("%v", got)
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatal("output echoed request text")
	}
}

func TestRunnerRunFailureHidesContentAndExitsNonzero(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, chatBody(`{"n":"LEAKED"}`))
	}))
	defer s.Close()
	cfg, req := writeRunnerFiles(t, s.URL+"/v1", goodRequest)
	var out, errb bytes.Buffer
	err := execute([]string{"runner", "run", "--config", cfg, "--request", req}, &out, &errb)
	if err == nil || strings.Contains(out.String(), "LEAKED") || strings.Contains(err.Error(), "LEAKED") {
		t.Fatalf("%v %s", err, out.String())
	}
	var res map[string]any
	json.Unmarshal(out.Bytes(), &res)
	if res["status"] != "failed" || res["error_code"] != "schema_violation" || res["content"] != nil {
		t.Fatalf("%v", res)
	}
}

func TestRunnerRunRejectsBadRequests(t *testing.T) {
	var hits atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer s.Close()
	for name, body := range map[string]string{
		"unknown field": strings.Replace(goodRequest, `"labels"`, `"extra":1,"labels"`, 1),
		"trailing":      goodRequest + `{}`,
		"missing ids":   `{"input":"x"}`,
		"array":         `[]`,
	} {
		cfg, req := writeRunnerFiles(t, s.URL+"/v1", body)
		var out, errb bytes.Buffer
		err := execute([]string{"runner", "run", "--config", cfg, "--request", req}, &out, &errb)
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("rejected requests reached the server")
	}
}

func TestRunnerHostedGuard(t *testing.T) {
	cfg, req := writeRunnerFiles(t, "https://api.example.com/v1", goodRequest)
	runnerEnv.LookupEnv = func(string) (string, bool) { t.Fatal("env lookup before guard"); return "", false }
	defer func() { runnerEnv.LookupEnv = nil }()
	for _, args := range [][]string{{"runner", "run", "--config", cfg, "--request", req}, {"runner", "smoke", "--config", cfg}} {
		var out, errb bytes.Buffer
		err := execute(args, &out, &errb)
		if err == nil || !strings.Contains(err.Error(), "--allow-hosted") || out.Len() != 0 {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestRunnerSmoke(t *testing.T) {
	answers := []string{`{"answer":"ok"}`, `{"title":"Trip","entities":[{"name":"Alice","kind":"person","mentions":2}],"confidence":0.9,"complete":true}`, `{"result":42}`}
	var n atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, chatBody(answers[n.Add(1)-1]))
	}))
	defer s.Close()
	cfg, _ := writeRunnerFiles(t, s.URL+"/v1", "{}")
	var out, errb bytes.Buffer
	if err := execute([]string{"runner", "smoke", "--config", cfg}, &out, &errb); err != nil {
		t.Fatal(err, out.String())
	}
	var res struct {
		Status string
		Checks []struct {
			Name        string
			OK          bool            `json:"ok"`
			SchemaValid *bool           `json:"schema_valid"`
			UsageKnown  map[string]bool `json:"usage_known"`
		}
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Status != "ok" || len(res.Checks) != 3 {
		t.Fatalf("%v %s", err, out.String())
	}
	for _, c := range res.Checks {
		if !c.OK || c.SchemaValid == nil || !*c.SchemaValid || !c.UsageKnown["input_tokens"] || c.UsageKnown["cache_write_tokens"] {
			t.Fatalf("%+v", c)
		}
	}
}

func TestRunnerSmokeWrongArithmeticFails(t *testing.T) {
	answers := []string{`{"answer":"ok"}`, `{"title":"T","entities":[{"name":"A","kind":"person","mentions":1}],"confidence":1,"complete":true}`, `{"result":41}`}
	var n atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, chatBody(answers[n.Add(1)-1]))
	}))
	defer s.Close()
	cfg, _ := writeRunnerFiles(t, s.URL+"/v1", "{}")
	var out, errb bytes.Buffer
	if err := execute([]string{"runner", "smoke", "--config", cfg}, &out, &errb); err == nil || !strings.Contains(out.String(), `"answer_ok":false`) {
		t.Fatalf("%v %s", err, out.String())
	}
}

func TestRunnerBadFlags(t *testing.T) {
	for _, args := range [][]string{{"runner"}, {"runner", "nope"}, {"runner", "run"}, {"runner", "smoke"}, {"runner", "smoke", "--config", "x", "--bogus"}} {
		var out, errb bytes.Buffer
		if args[len(args)-1] == "runner" {
			continue // the bare group prints help
		}
		if err := execute(args, &out, &errb); err == nil {
			t.Errorf("%v: expected an error", args)
		}
	}
}

func TestRunnerRequestStrictJSONAndTimeoutBounds(t *testing.T) {
	var hits atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer s.Close()
	for name, body := range map[string]string{
		"duplicate key":    strings.Replace(goodRequest, `"task_id":"t",`, `"task_id":"t","task_id":"u",`, 1),
		"invalid utf8":     strings.Replace(goodRequest, "SECRET-INPUT", "bad\xff", 1),
		"lone surrogate":   strings.Replace(goodRequest, "SECRET-INPUT", `bad\ud800`, 1),
		"timeout overflow": strings.Replace(goodRequest, `"timeout_ms":5000`, `"timeout_ms":9223372036854775807`, 1),
		"timeout over 24h": strings.Replace(goodRequest, `"timeout_ms":5000`, `"timeout_ms":86400001`, 1),
	} {
		cfg, req := writeRunnerFiles(t, s.URL+"/v1", body)
		var out, errb bytes.Buffer
		if err := execute([]string{"runner", "run", "--config", cfg, "--request", req}, &out, &errb); err == nil || out.Len() != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d backend calls", hits.Load())
	}
}
