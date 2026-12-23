package openaicompat_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

const schema = `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`

func req() runner.Request {
	return runner.Request{TaskID: "t", AttemptID: "a", Instructions: "SYS", Input: "USER", Schema: []byte(schema)}
}

func newBackend(t *testing.T, url string, mod func(*openaicompat.Config)) *openaicompat.Backend {
	t.Helper()
	cfg := openaicompat.Config{BaseURL: url + "/v1", Model: "m", ModelRevision: "r", Temperature: f64(0.25), MaxOutputTokens: 77, SchemaMode: runner.SchemaModeNone}
	if mod != nil {
		mod(&cfg)
	}
	b, err := openaicompat.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func serve(t *testing.T, body string, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func chat(content, finish, extraMsg, usage string) string {
	c, _ := json.Marshal(content)
	if usage != "" {
		usage = `,"usage":` + usage
	}
	return `{"model":"m-served","choices":[{"finish_reason":"` + finish + `","message":{"role":"assistant","content":` + string(c) + extraMsg + `}}]` + usage + `}`
}

func run(t *testing.T, b runner.Backend, r runner.Request) runner.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := runner.Run(ctx, b, r)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRequestShapeAndOK(t *testing.T) {
	var got map[string]any
	var auth, path string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, chat(`{"n":4}`, "stop", "", `{"prompt_tokens":11,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2,"cache_write_tokens":5},"completion_tokens_details":{"reasoning_tokens":1}}`))
	}))
	defer s.Close()
	b := newBackend(t, s.URL, func(c *openaicompat.Config) {
		c.APIKeyEnv = "KEY"
		c.LookupEnv = func(string) (string, bool) { return "sekret", true }
	})
	res := run(t, b, req())
	if res.Status != runner.StatusOK || string(res.Payload) != `{"n":4}` {
		t.Fatalf("%+v", res)
	}
	u := res.Usage
	if u.AdapterAttempts != 1 || *u.ProviderRequests != 1 || *u.InputTokens != 11 || *u.OutputTokens != 3 || *u.CacheReadTokens != 2 || *u.CacheWriteTokens != 5 || *u.ReasoningTokens != 1 || u.Cost.Amount != nil || u.Cost.Source != runner.CostUnknown {
		t.Fatalf("%+v", u)
	}
	if res.Backend.ActualModel != "m-served" || res.Backend.RequestedModel != "m" || res.Backend.Kind != "openai-compatible" || res.Backend.AdapterVersion != openaicompat.AdapterVersion || res.Backend.ServerVersion != "" {
		t.Fatalf("%+v", res.Backend)
	}
	if path != "/v1/chat/completions" || auth != "Bearer sekret" {
		t.Fatalf("path=%q auth=%q", path, auth)
	}
	msgs := got["messages"].([]any)
	if got["model"] != "m" || got["max_tokens"] != float64(77) || got["temperature"] != 0.25 || len(msgs) != 2 ||
		msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != "SYS" ||
		msgs[1].(map[string]any)["role"] != "user" || msgs[1].(map[string]any)["content"] != "USER" {
		t.Fatalf("%v", got)
	}
	if _, has := got["response_format"]; has {
		t.Fatal("response_format must be absent when unsupported")
	}
}

func TestRequestLimitOverridesAndNativeSchema(t *testing.T) {
	var got map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, chat(`{"n":4}`, "stop", "", ""))
	}))
	defer s.Close()
	b := newBackend(t, s.URL, func(c *openaicompat.Config) { c.SchemaMode = runner.SchemaModeNative })
	if b.Profile().JSONSchemaMode != runner.SchemaModeNative {
		t.Fatal("profile mode")
	}
	r := req()
	r.Limits.MaxOutputTokens = 33
	res := run(t, b, r)
	if res.Status != runner.StatusOK || got["max_tokens"] != float64(33) {
		t.Fatalf("%+v %v", res, got)
	}
	rf := got["response_format"].(map[string]any)
	js := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["strict"] != true || js["schema"].(map[string]any)["type"] != "object" {
		t.Fatalf("%v", rf)
	}
	if res.Usage.InputTokens != nil || res.Usage.OutputTokens != nil {
		t.Fatalf("absent usage must be nil: %+v", res.Usage)
	}
}

func TestUsageUnknownWhenInvalid(t *testing.T) {
	for name, usage := range map[string]string{
		"negative":   `{"prompt_tokens":-1,"completion_tokens":-5}`,
		"float":      `{"prompt_tokens":1.5,"completion_tokens":2.0}`,
		"string":     `{"prompt_tokens":"3","completion_tokens":null}`,
		"huge":       `{"prompt_tokens":99999999999999999999,"completion_tokens":1e3}`,
		"not object": `[1]`,
		"absent":     ``,
	} {
		t.Run(name, func(t *testing.T) {
			s := serve(t, chat(`{"n":1}`, "stop", "", usage), nil)
			res := run(t, newBackend(t, s.URL, nil), req())
			if res.Status != runner.StatusOK {
				t.Fatalf("%+v", res)
			}
			if res.Usage.InputTokens != nil || res.Usage.OutputTokens != nil || res.Usage.CacheReadTokens != nil || res.Usage.ReasoningTokens != nil {
				t.Fatalf("%+v", res.Usage)
			}
		})
	}
}

func TestResponseClassification(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		status runner.Status
		code   runner.ErrorCode
	}{
		{"length", chat(`{"n":1}`, "length", "", `{"prompt_tokens":5,"completion_tokens":6}`), runner.StatusFailed, runner.CodeTruncated},
		{"tool calls", chat(``, "tool_calls", `,"tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":"{}"}}]`, ""), runner.StatusFailed, runner.CodeToolCall},
		{"tool calls with valid content", chat(`{"n":1}`, "stop", `,"tool_calls":[{"id":"x"}]`, ""), runner.StatusFailed, runner.CodeToolCall},
		{"function call", chat(`{"n":1}`, "stop", `,"function_call":{"name":"f"}`, ""), runner.StatusFailed, runner.CodeToolCall},
		{"refusal", chat(``, "stop", `,"refusal":"I cannot"`, ""), runner.StatusFailed, runner.CodeRefusal},
		{"content filter", chat(`{"n":1}`, "content_filter", "", ""), runner.StatusFailed, runner.CodeRefusal},
		{"odd finish", chat(`{"n":1}`, "weird", "", ""), runner.StatusFailed, runner.CodeMalformedResponse},
		{"malformed json", chat(`{"n":`, "stop", "", ""), runner.StatusFailed, runner.CodeMalformedJSON},
		{"trailing json", chat(`{"n":1}{"n":2}`, "stop", "", ""), runner.StatusFailed, runner.CodeMalformedJSON},
		{"null content", `{"choices":[{"finish_reason":"stop","message":{"content":null}}]}`, runner.StatusFailed, runner.CodeMalformedJSON},
		{"schema violation", chat(`{"n":"x"}`, "stop", "", ""), runner.StatusFailed, runner.CodeSchemaViolation},
		{"no choices", `{"choices":[]}`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"not json", `<html>`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"missing finish reason", `{"choices":[{"message":{"content":"{\"n\":1}"}}]}`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"null finish reason", `{"choices":[{"finish_reason":null,"message":{"content":"{\"n\":1}"}}]}`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"empty finish reason", chat(`{"n":1}`, "", "", ""), runner.StatusFailed, runner.CodeMalformedResponse},
		{"duplicate content", `{"choices":[{"finish_reason":"stop","message":{"content":"{","content":"{\"n\":1}"}}]}`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"duplicate top-level", `{"choices":[],"choices":[{"finish_reason":"stop","message":{"content":"{\"n\":1}"}}]}`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"invalid utf8 envelope", "{\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"content\":\"{\\\"n\\\":1}\\u00ff\xff\"}}]}", runner.StatusFailed, runner.CodeMalformedResponse},
		{"lone surrogate envelope", `{"choices":[{"finish_reason":"stop","message":{"content":"\ud800"}}]}`, runner.StatusFailed, runner.CodeMalformedResponse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := serve(t, tc.body, nil)
			res := run(t, newBackend(t, s.URL, nil), req())
			if res.Status != tc.status || res.ErrorCode != tc.code {
				t.Fatalf("%+v", res)
			}
			if tc.status != runner.StatusOK && res.Payload != nil {
				t.Fatal("payload on failure")
			}
		})
	}
	// usage survives a truncation failure
	s := serve(t, tests[0].body, nil)
	res := run(t, newBackend(t, s.URL, nil), req())
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 5 {
		t.Fatalf("%+v", res.Usage)
	}
}

func TestPromptModeWireBytes(t *testing.T) {
	var got map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, chat(`{"n":4}`, "stop", "", ""))
	}))
	defer s.Close()
	b := newBackend(t, s.URL, func(c *openaicompat.Config) { c.SchemaMode = runner.SchemaModePrompt })
	if p := b.Profile(); p.JSONSchemaMode != runner.SchemaModePrompt || p.SchemaFraming != runner.SchemaFramingVersion {
		t.Fatalf("%+v", p)
	}
	res := run(t, b, req())
	if res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	sys := got["messages"].([]any)[0].(map[string]any)["content"]
	want := "SYS\n\nReturn exactly one JSON value that conforms to this JSON Schema:\n" + `{"additionalProperties":false,"properties":{"n":{"type":"integer"}},"required":["n"],"type":"object"}`
	if sys != want {
		t.Fatalf("got %q want %q", sys, want)
	}
	if _, has := got["response_format"]; has {
		t.Fatal("prompt mode must not send response_format")
	}
}

func TestOversizedResponse(t *testing.T) {
	s := serve(t, chat(strings.Repeat("x", 4000), "stop", "", ""), nil)
	b := newBackend(t, s.URL, func(c *openaicompat.Config) { c.MaxResponseBytes = 1000 })
	res := run(t, b, req())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeOutputTooLarge || res.Usage.InputTokens != nil {
		t.Fatalf("%+v", res)
	}
	// content within the response cap but over the request's output limit
	r := req()
	r.Limits.MaxOutputBytes = 100
	s3 := serve(t, chat(`{"n":1,"pad":"`+strings.Repeat("p", 500)+`"}`, "stop", "", ""), nil)
	res = run(t, newBackend(t, s3.URL, nil), r)
	if res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%+v", res)
	}
}

func TestNon2xx(t *testing.T) {
	for _, code := range []int{400, 401, 404, 429, 500, 503} {
		var hits atomic.Int64
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(code)
			io.WriteString(w, `{"error":"BODY-CANARY sk-live-123"}`)
		}))
		res := run(t, newBackend(t, s.URL, nil), req())
		s.Close()
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != code || hits.Load() != 1 {
			t.Fatalf("%d: %+v hits=%d", code, res, hits.Load())
		}
		if res.Usage.ProviderRequests == nil || *res.Usage.ProviderRequests != 1 || res.Usage.InputTokens != nil {
			t.Fatalf("%+v", res.Usage)
		}
		if strings.Contains(res.Diagnostics.Detail, "CANARY") {
			t.Fatal("body leaked")
		}
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		io.WriteString(w, chat(`{"n":1}`, "stop", "", ""))
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	b := newBackend(t, redir.URL, func(c *openaicompat.Config) {
		c.APIKeyEnv = "K"
		c.LookupEnv = func(string) (string, bool) { return "k", true }
	})
	res := run(t, b, req())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeHTTPStatus || res.Diagnostics.HTTPStatus != 307 || targetHits.Load() != 0 {
		t.Fatalf("%+v target hits=%d", res, targetHits.Load())
	}
}

func TestCancelDuringServerDelay(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	b := newBackend(t, s.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	res, err := runner.Run(ctx, b, req())
	if err != nil || res.Status != runner.StatusCancelled || res.ErrorCode != runner.CodeCancelled || res.Payload != nil || res.Usage.InputTokens != nil || res.Usage.AdapterAttempts != 1 {
		t.Fatalf("%v %+v", err, res)
	}
	// deadline expiry is also a local stop
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	res, _ = runner.Run(ctx2, b, req())
	// a deadline after the request was written leaves the outcome unknown, not cancelled
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome || res.Diagnostics.Detail != "deadline exceeded after dispatch" ||
		res.Usage.InputTokens != nil || res.Payload != nil {
		t.Fatalf("%+v", res)
	}
}

func TestCancelBeforeSend(t *testing.T) {
	var hits atomic.Int64
	s := serve(t, chat(`{"n":1}`, "stop", "", ""), &hits)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := runner.Run(ctx, newBackend(t, s.URL, nil), req())
	if err != nil || res.Status != runner.StatusCancelled || hits.Load() != 0 {
		t.Fatalf("%v %+v hits=%d", err, res, hits.Load())
	}
	// Direct Generate with a cancelled ctx also never sends.
	c := newBackend(t, s.URL, nil).Generate(ctx, req())
	if c.Status != runner.StatusCancelled || hits.Load() != 0 {
		t.Fatalf("%+v", c)
	}
}

func TestTransportFailureAfterWriteIsUnknown(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer s.Close()
	res := run(t, newBackend(t, s.URL, nil), req())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeTransport || res.Usage.ProviderRequests != nil || res.Usage.AdapterAttempts != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestBodyReadFailureIsUnknown(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(200)
		io.WriteString(w, `{"choices"`)
	}))
	defer s.Close()
	res := run(t, newBackend(t, s.URL, nil), req())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeTransport || res.Diagnostics.HTTPStatus != 200 {
		t.Fatalf("%+v", res)
	}
}

func TestHTTPClientTimeoutIsNotTransportRetryable(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer s.Close()
	defer close(release)
	transport := &http.Transport{ResponseHeaderTimeout: 10 * time.Millisecond}
	defer transport.CloseIdleConnections()
	b := newBackend(t, s.URL, func(c *openaicompat.Config) {
		c.HTTPClient = &http.Client{Transport: transport}
	})
	res := run(t, b, req())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome {
		t.Fatalf("timeout became transport-retryable: %+v", res)
	}
}

func TestConnectionRefusedIsFailedTransport(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	l.Close()
	res := run(t, newBackend(t, url, nil), req())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeTransport || res.Usage.ProviderRequests == nil || *res.Usage.ProviderRequests != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestRejectedRequestMakesNoHTTPCall(t *testing.T) {
	var hits atomic.Int64
	s := serve(t, chat(`{"n":1}`, "stop", "", ""), &hits)
	b := newBackend(t, s.URL, nil)
	cases := map[string]func(*runner.Request){
		"no attempt": func(r *runner.Request) { r.AttemptID = "" },
		"no schema":  func(r *runner.Request) { r.Schema = nil },
		"anyOf":      func(r *runner.Request) { r.Schema = []byte(`{"anyOf":[{"type":"string"}]}`) },
		"oversize":   func(r *runner.Request) { r.Limits.MaxInputBytes = 3 },
		"token cap":  func(r *runner.Request) { r.Limits.MaxTotalTokens = 5 },
		"cost cap":   func(r *runner.Request) { r.Limits.MaxCost = "0.01" },
	}
	for name, f := range cases {
		r := req()
		f(&r)
		_, err := runner.Run(context.Background(), b, r)
		if err == nil || (!errors.Is(err, runner.ErrInvalid) && !errors.Is(err, runner.ErrUnsupported)) {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("server hit %d times", hits.Load())
	}
}

func TestDiagnosticsNeverContainCanary(t *testing.T) {
	canary := "CANARY-9d21"
	bodies := map[string]string{
		"output canary":    chat(`{"n":1,"`+canary+`":2}`, "stop", "", ""),
		"malformed":        chat(canary+` {`, "stop", "", ""),
		"refusal":          chat("", "stop", `,"refusal":"`+canary+`"`, ""),
		"tool":             chat(canary, "stop", `,"tool_calls":[{"id":"`+canary+`"}]`, ""),
		"finish":           chat(`{"n":1}`, canary, "", ""),
		"not chat":         canary,
		"schema value":     chat(`{"n":"`+canary+`"}`, "stop", "", ""),
		"nested violation": chat(`[{"`+canary+`":1}]`, "stop", "", ""),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			s := serve(t, body, nil)
			r := req()
			r.Input, r.Instructions = canary+" input", canary+" instructions"
			res := run(t, newBackend(t, s.URL, nil), r)
			blob, _ := json.Marshal(res)
			// The fingerprint and payload are hashes/payloads; everything else must be clean.
			res.Fingerprint, res.Payload = "", nil
			blob, _ = json.Marshal(res)
			if strings.Contains(string(blob), canary) {
				t.Fatalf("canary leaked: %s", blob)
			}
		})
	}
}

func TestNewValidation(t *testing.T) {
	ok := openaicompat.Config{BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", MaxOutputTokens: 1, SchemaMode: "none"}
	mods := map[string]func(*openaicompat.Config){
		"no url":      func(c *openaicompat.Config) { c.BaseURL = "" },
		"creds":       func(c *openaicompat.Config) { c.BaseURL = "http://u:p@127.0.0.1/v1" },
		"query":       func(c *openaicompat.Config) { c.BaseURL = "http://127.0.0.1/v1?k=1" },
		"scheme":      func(c *openaicompat.Config) { c.BaseURL = "ftp://127.0.0.1/v1" },
		"no model":    func(c *openaicompat.Config) { c.Model = "" },
		"no revision": func(c *openaicompat.Config) { c.ModelRevision = "" },
		"no tokens":   func(c *openaicompat.Config) { c.MaxOutputTokens = 0 },
		"schema mode": func(c *openaicompat.Config) { c.SchemaMode = "yes" },
		"temp":        func(c *openaicompat.Config) { c.Temperature = f64(3) },
		"tlp":         func(c *openaicompat.Config) { c.TokenLimitParam = "max_output" },
		"effort":      func(c *openaicompat.Config) { c.ReasoningEffort = "Low" },
		"key unset": func(c *openaicompat.Config) {
			c.APIKeyEnv = "X"
			c.LookupEnv = func(string) (string, bool) { return "", false }
		},
	}
	for name, f := range mods {
		c := ok
		f(&c)
		if _, err := openaicompat.New(c); !errors.Is(err, runner.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := openaicompat.New(ok); err != nil {
		t.Fatal(err)
	}
}

func TestProfileIsDeepCopy(t *testing.T) {
	var got map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, chat(`{"n":1}`, "stop", "", ""))
	}))
	defer s.Close()
	b := newBackend(t, s.URL, nil)
	fp1, _ := runner.Fingerprint(req(), b.Profile())
	*b.Profile().Temperature = 1.75
	p := b.Profile()
	*p.Temperature = 1.75
	if res := run(t, b, req()); res.Status != runner.StatusOK || res.Fingerprint != fp1 {
		t.Fatalf("%+v", res)
	}
	if got["temperature"] != 0.25 {
		t.Fatalf("wire temperature changed: %v", got["temperature"])
	}
}

func f64(f float64) *float64 { return &f }

func TestWireDialects(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(*openaicompat.Config)
		present []string
		absent  []string
	}{
		{"legacy", nil, []string{"max_tokens", "temperature"}, []string{"max_completion_tokens", "reasoning_effort"}},
		{"explicit max_tokens", func(c *openaicompat.Config) { c.TokenLimitParam = "max_tokens" }, []string{"max_tokens"}, []string{"max_completion_tokens"}},
		{"openai", func(c *openaicompat.Config) {
			c.Temperature, c.TokenLimitParam, c.ReasoningEffort = nil, "max_completion_tokens", "low"
		}, []string{"max_completion_tokens", "reasoning_effort"}, []string{"max_tokens", "temperature"}},
		{"temp zero is sent", func(c *openaicompat.Config) { c.Temperature = f64(0) }, []string{"temperature"}, nil},
	}
	for _, tc := range cases {
		var got map[string]any
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&got)
			io.WriteString(w, chat(`{"n":1}`, "stop", "", ""))
		}))
		b := newBackend(t, s.URL, tc.mod)
		if res := run(t, b, req()); res.Status != runner.StatusOK {
			t.Fatalf("%s: %+v", tc.name, res)
		}
		s.Close()
		for _, k := range tc.present {
			if _, ok := got[k]; !ok {
				t.Errorf("%s: %s missing", tc.name, k)
			}
		}
		for _, k := range tc.absent {
			if _, ok := got[k]; ok {
				t.Errorf("%s: %s must be absent", tc.name, k)
			}
		}
		if tc.name == "openai" && (got["max_completion_tokens"] != float64(77) || got["reasoning_effort"] != "low") {
			t.Errorf("%v", got)
		}
	}
}

func TestProfileDialectIdentity(t *testing.T) {
	legacy := newBackend(t, "http://127.0.0.1:1", func(c *openaicompat.Config) { c.TokenLimitParam = "max_tokens" }).Profile()
	if legacy.TokenLimitParam != "" || legacy.ReasoningEffort != "" || legacy.Temperature == nil || *legacy.Temperature != 0.25 {
		t.Fatalf("%+v", legacy)
	}
	p := newBackend(t, "http://127.0.0.1:1", func(c *openaicompat.Config) {
		c.Temperature, c.TokenLimitParam, c.ReasoningEffort = nil, "max_completion_tokens", "xhigh"
	}).Profile()
	if p.TokenLimitParam != "max_completion_tokens" || p.ReasoningEffort != "xhigh" || p.Temperature != nil {
		t.Fatalf("%+v", p)
	}
}
