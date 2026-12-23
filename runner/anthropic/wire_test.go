package anthropic_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/anthropic"
)

func decodeBody(t *testing.T, c captured) obj {
	t.Helper()
	var m obj
	if err := json.Unmarshal(c.Body, &m); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	return m
}

// A02: the captured request carries exactly the pinned wire choices.
func TestRequestShapeGolden(t *testing.T) {
	f := okFake(t)
	res := run(t, newBackend(t, f))
	if res.Status != runner.StatusOK {
		t.Fatalf("status %s %s", res.Status, res.ErrorCode)
	}
	if got := f.posts.Load(); got != 1 {
		t.Fatalf("posts %d", got)
	}
	c := f.last(t)
	if c.Method != "POST" || c.Path != "/v1/messages" {
		t.Fatalf("%s %s", c.Method, c.Path)
	}
	// the official SDK sends its API key as a bearer credential; nothing else may carry it
	if c.Header.Get("Authorization") != "Bearer "+dummyKey || c.Header.Get("X-Api-Key") != "" {
		t.Fatalf("auth headers: key=%q authz=%q", c.Header.Get("X-Api-Key"), c.Header.Get("Authorization"))
	}
	if v := c.Header.Get("Anthropic-Version"); v != "2026-10-21" {
		t.Fatalf("anthropic-version %q", v)
	}
	if c.Header.Get("Anthropic-Beta") != "" {
		t.Fatalf("beta header sent: %q", c.Header.Get("Anthropic-Beta"))
	}
	m := decodeBody(t, c)
	allowed := map[string]bool{"model": true, "max_tokens": true, "system": true, "messages": true, "thinking": true, "output_config": true, "service_tier": true, "inference_geo": true}
	for k := range m {
		if !allowed[k] {
			t.Errorf("unexpected request member %q", k)
		}
	}
	for k := range allowed {
		if _, ok := m[k]; !ok {
			t.Errorf("missing request member %q", k)
		}
	}
	if m["model"] != "claude-haiku-5-5" || m["max_tokens"] != float64(1024) {
		t.Fatalf("model/max_tokens: %v %v", m["model"], m["max_tokens"])
	}
	if th, _ := json.Marshal(m["thinking"]); string(th) != `{"display":"omitted","type":"adaptive"}` {
		t.Fatalf("thinking %s", th)
	}
	oc := m["output_config"].(obj)
	if oc["effort"] != "medium" {
		t.Fatalf("effort %v", oc["effort"])
	}
	fm := oc["format"].(obj)
	if fm["type"] != "json_schema" {
		t.Fatalf("format %v", fm)
	}
	var want, got any
	json.Unmarshal([]byte(testSchema), &want)
	got = fm["schema"]
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(got)
	if string(wb) != string(gb) {
		t.Fatalf("schema %s != %s", gb, wb)
	}
	msgs := m["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(obj)["role"] != "user" {
		t.Fatalf("messages %v (no assistant prefill allowed)", msgs)
	}
	body := string(c.Body)
	if !strings.Contains(body, "the input text") || !strings.Contains(body, "Judge the answer.") {
		t.Fatalf("input/instructions missing from the request")
	}
	for _, bad := range []string{"cache_control", "fallbacks", "temperature", "top_p", "top_k", "tools", "stop_sequences", `"stream"`, `"speed"`} {
		if strings.Contains(body, bad) {
			t.Errorf("request must not contain %q", bad)
		}
	}
}

func TestMaxTokensFromRequestLimit(t *testing.T) {
	f := okFake(t)
	req := request()
	req.Limits.MaxOutputTokens = 77
	if res := runCtx(t, t.Context(), newBackend(t, f), req); res.Status != runner.StatusOK {
		t.Fatal(res.Status)
	}
	if m := decodeBody(t, f.last(t)); m["max_tokens"] != float64(77) {
		t.Fatalf("max_tokens %v", m["max_tokens"])
	}
}

func TestEmptyInstructionsOmitSystem(t *testing.T) {
	f := okFake(t)
	req := request()
	req.Instructions = ""
	if res := runCtx(t, t.Context(), newBackend(t, f), req); res.Status != runner.StatusOK {
		t.Fatal(res.Status)
	}
	if _, ok := decodeBody(t, f.last(t))["system"]; ok {
		t.Fatal("empty system block sent")
	}
}

func TestAPIVersionHeaderFollowsProfile(t *testing.T) {
	f := okFake(t)
	b := newBackend(t, f, func(o *anthropic.Options) { o.Profile.APIVersion = "2026-11-01" })
	if res := run(t, b); res.Status != runner.StatusOK {
		t.Fatal(res.Status)
	}
	if v := f.last(t).Header.Get("Anthropic-Version"); v != "2026-11-01" {
		t.Fatalf("anthropic-version %q", v)
	}
}

// Integers in the schema must stay integers on the wire.
func TestSchemaNumbersSurviveTheWire(t *testing.T) {
	f := okFake(t)
	req := request()
	req.Schema = []byte(`{"type":"object","properties":{"n":{"type":"integer","enum":[1,9007199254740993]}},"additionalProperties":false}`)
	newBackend(t, f).Generate(t.Context(), req)
	if body := string(f.last(t).Body); !strings.Contains(body, `"enum":[1,9007199254740993]`) {
		t.Fatalf("schema numbers changed: %s", body)
	}
}

func TestEffortIsSent(t *testing.T) {
	for _, e := range []string{"low", "medium", "high", "max"} {
		f := okFake(t)
		b := newBackend(t, f, func(o *anthropic.Options) { o.Profile.ReasoningEffort = e })
		if res := run(t, b); res.Status != runner.StatusOK {
			t.Fatal(res.Status)
		}
		if got := decodeBody(t, f.last(t))["output_config"].(obj)["effort"]; got != e {
			t.Fatalf("effort %v want %s", got, e)
		}
	}
}

// New rejects every setting the first slice does not support, before any dispatch.
func TestNewRejectsUnsupported(t *testing.T) {
	f := okFake(t)
	temp := 0.5
	tests := map[string]func(*anthropic.Options){
		"temperature":       func(o *anthropic.Options) { o.Profile.Temperature = &temp },
		"token limit param": func(o *anthropic.Options) { o.Profile.TokenLimitParam = "max_completion_tokens" },
		"schema none":       func(o *anthropic.Options) { o.Profile.JSONSchemaMode = runner.SchemaModeNone },
		"schema prompt": func(o *anthropic.Options) {
			o.Profile.JSONSchemaMode = runner.SchemaModePrompt
			o.Profile.SchemaFraming = runner.SchemaFramingVersion
		},
		"effort xhigh":       func(o *anthropic.Options) { o.Profile.ReasoningEffort = "xhigh" },
		"effort empty":       func(o *anthropic.Options) { o.Profile.ReasoningEffort = "" },
		"no max tokens":      func(o *anthropic.Options) { o.Profile.MaxOutputTokens = 0 },
		"no model":           func(o *anthropic.Options) { o.Profile.Model = "" },
		"wrong kind":         func(o *anthropic.Options) { o.Profile.Kind = "openai-compatible" },
		"wrong adapter":      func(o *anthropic.Options) { o.Profile.AdapterVersion = "anthropic/0" },
		"no api version":     func(o *anthropic.Options) { o.Profile.APIVersion = "" },
		"wrong thinking":     func(o *anthropic.Options) { o.Profile.Thinking = "enabled" },
		"empty key":          func(o *anthropic.Options) { o.APIKey = "" },
		"base url override":  func(o *anthropic.Options) { o.BaseURL = "http://127.0.0.1:9" },
		"bad base url":       func(o *anthropic.Options) { o.Profile.BaseURL = "ftp://x" },
		"base url creds":     func(o *anthropic.Options) { o.Profile.BaseURL = "http://u:p@127.0.0.1:9" },
		"negative req bytes": func(o *anthropic.Options) { o.MaxRequestBytes = -1 },
	}
	for name, mut := range tests {
		if _, err := anthropic.New(options(f, mut)); !errors.Is(err, runner.ErrInvalid) && !errors.Is(err, runner.ErrUnsupported) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if f.posts.Load() != 0 {
		t.Fatal("New must not send anything")
	}
}

func TestNewAcceptsMatchingBaseURLOverride(t *testing.T) {
	f := okFake(t)
	if _, err := anthropic.New(options(f, func(o *anthropic.Options) { o.BaseURL = f.srv.URL })); err != nil {
		t.Fatal(err)
	}
}

func TestProfileIsACopy(t *testing.T) {
	f := okFake(t)
	b := newBackend(t, f)
	p := b.Profile()
	if p.Kind != "anthropic" || p.Model != "claude-haiku-5-5" || p.APIVersion != "2026-10-21" || p.Thinking != "adaptive-omitted" || p.AdapterVersion != "anthropic/3" {
		t.Fatalf("%+v", p)
	}
}

func TestRequestOverMaxRequestBytesNeverDispatches(t *testing.T) {
	f := okFake(t)
	b := newBackend(t, f, func(o *anthropic.Options) { o.MaxRequestBytes = 300 })
	req := request()
	req.Input = strings.Repeat("x", 4000)
	res := runCtx(t, t.Context(), b, req)
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeInvalidRequest || f.posts.Load() != 0 {
		t.Fatalf("%s %s posts=%d", res.Status, res.ErrorCode, f.posts.Load())
	}
	if !eq(res.Usage.ProviderRequests, 0) || certainty(res) != runner.BillingFreeProven || evidence(res) != runner.EvidenceNoRequest {
		t.Fatalf("usage %+v billing %+v", res.Usage, res.Usage.Billing)
	}
}
