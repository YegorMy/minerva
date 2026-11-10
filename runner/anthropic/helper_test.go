package anthropic_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"aluna/minerva/runner"
	"aluna/minerva/runner/anthropic"
)

const dummyKey = "test-dummy-key-0000" // synthetic; never a real credential

const testSchema = `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`

type captured struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// fake is an httptest Anthropic server. handler decides the reply; every POST is counted before it runs.
type fake struct {
	srv     *httptest.Server
	posts   atomic.Int64
	mu      sync.Mutex
	reqs    []captured
	handler func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newFake(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte)) *fake {
	t.Helper()
	f := &fake{handler: h}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.posts.Add(1)
		f.mu.Lock()
		f.reqs = append(f.reqs, captured{r.Method, r.URL.Path, r.Header.Clone(), body})
		f.mu.Unlock()
		f.handler(w, r, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) last(t *testing.T) captured {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("no request reached the fake server")
	}
	return f.reqs[len(f.reqs)-1]
}

func testProfile(base string) runner.Profile {
	return runner.Profile{Kind: anthropic.Kind, BaseURL: base, Model: "claude-haiku-5-5", MaxOutputTokens: 1024,
		JSONSchemaMode: runner.SchemaModeNative, ReasoningEffort: "medium", AdapterVersion: anthropic.AdapterVersion,
		APIVersion: anthropic.DefaultAPIVersion, Thinking: anthropic.ThinkingAdaptiveOmitted}
}

func options(f *fake, mut ...func(*anthropic.Options)) anthropic.Options {
	o := anthropic.Options{Profile: testProfile(f.srv.URL), APIKey: dummyKey, HTTPClient: f.srv.Client()}
	for _, m := range mut {
		m(&o)
	}
	return o
}

func newBackend(t *testing.T, f *fake, mut ...func(*anthropic.Options)) *anthropic.Backend {
	t.Helper()
	b, err := anthropic.New(options(f, mut...))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return b
}

func request() runner.Request {
	return runner.Request{TaskID: "t1", AttemptID: "a1", Instructions: "Judge the answer.", Input: "the input text", Schema: []byte(testSchema)}
}

func run(t *testing.T, b runner.Backend) runner.Result {
	t.Helper()
	return runCtx(t, context.Background(), b, request())
}

func runCtx(t *testing.T, ctx context.Context, b runner.Backend, req runner.Request) runner.Result {
	t.Helper()
	res, err := runner.Run(ctx, b, req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

type obj = map[string]any

func usage(in, out, cr, cw int64) obj {
	return obj{"input_tokens": in, "output_tokens": out, "cache_read_input_tokens": cr, "cache_creation_input_tokens": cw}
}

func text(s string) obj { return obj{"type": "text", "text": s} }

// message builds a Messages API response body.
func message(stop any, usageObj obj, blocks ...obj) obj {
	if blocks == nil {
		blocks = []obj{text(`{"ok":true}`)}
	}
	return obj{"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-haiku-5-5",
		"content": blocks, "stop_reason": stop, "stop_sequence": nil, "usage": usageObj}
}

func reply(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

func replier(status int, v any) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) { reply(w, status, v) }
}

func okFake(t *testing.T) *fake {
	return newFake(t, replier(200, message("end_turn", usage(10, 5, 0, 0))))
}

func i64(n int64) *int64 { return &n }

func eq(p *int64, want int64) bool { return p != nil && *p == want }

func certainty(r runner.Result) runner.BillingCertainty {
	if r.Usage.Billing == nil {
		return ""
	}
	return r.Usage.Billing.Certainty
}

func evidence(r runner.Result) string {
	if r.Usage.Billing == nil {
		return ""
	}
	return r.Usage.Billing.Evidence
}
