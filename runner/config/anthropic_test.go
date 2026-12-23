package config_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/config"
)

const goodAnthropic = `{"provider":"anthropic","model":"claude-haiku-5-5","model_revision":"","max_output_tokens":2048,"schema_mode":"native","reasoning_effort":"medium","api_key_env":"MINERVA_TEST_ANTHROPIC_KEY"}`

func TestAnthropicParseNoEnv(t *testing.T) {
	t.Setenv("MINERVA_TEST_ANTHROPIC_KEY", "")
	s, err := config.Parse([]byte(goodAnthropic))
	if err != nil {
		t.Fatal(err)
	}
	if s.Provider != config.ProviderAnthropic || !s.Hosted() {
		t.Fatalf("%+v hosted=%v", s, s.Hosted())
	}
	// "native" may also be omitted; an explicit api_version is accepted
	if _, err := config.Parse([]byte(strings.Replace(goodAnthropic, `"schema_mode":"native",`, `"api_version":"2026-10-21",`, 1))); err != nil {
		t.Fatal(err)
	}
}

func TestAnthropicRejects(t *testing.T) {
	r := func(old, new string) string { return strings.Replace(goodAnthropic, old, new, 1) }
	tests := map[string]string{
		"no key env":      r(`"api_key_env":"MINERVA_TEST_ANTHROPIC_KEY"`, `"api_key_env":""`),
		"key not a name":  r(`MINERVA_TEST_ANTHROPIC_KEY`, `sk-ant abc`),
		"temperature":     r(`"model_revision":"",`, `"temperature":0,`),
		"token param":     r(`"model_revision":"",`, `"token_limit_param":"max_tokens",`),
		"binary path":     r(`"model_revision":"",`, `"binary_path":"/bin/x",`),
		"schema prompt":   r(`"native"`, `"prompt"`),
		"schema none":     r(`"native"`, `"none"`),
		"effort xhigh":    r(`"medium"`, `"xhigh"`),
		"effort missing":  r(`"reasoning_effort":"medium",`, ``),
		"effort bad":      r(`"medium"`, `"Medium!"`),
		"no max tokens":   r(`"max_output_tokens":2048`, `"max_output_tokens":0`),
		"no model":        r(`"model":"claude-haiku-5-5"`, `"model":""`),
		"bad api version": r(`"model_revision":"",`, `"api_version":"latest",`),
		"base url creds":  r(`"model_revision":"",`, `"base_url":"https://u:p@api.example.com","model_revision":"",`),
		"base url query":  r(`"model_revision":"",`, `"base_url":"https://api.example.com/?k=v","model_revision":"",`),
		"bad timeout":     r(`"model_revision":"",`, `"timeout":"forever",`),
	}
	for name, in := range tests {
		if _, err := config.Parse([]byte(in)); !errors.Is(err, runner.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := config.Parse([]byte(strings.Replace(goodAnthropic, `"model_revision":"",`, `"timeout":"90s",`, 1))); err != nil {
		t.Errorf("explicit timeout: %v", err)
	}
}

func TestAnthropicHostedBeforeLookupEnv(t *testing.T) {
	s, err := config.Parse([]byte(goodAnthropic))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	spy := func(n string) (string, bool) { names = append(names, n); return "dummy-test-key", true }
	_, err = config.New(s, config.Options{LookupEnv: spy})
	if !errors.Is(err, runner.ErrHosted) || len(names) != 0 {
		t.Fatalf("err=%v lookups=%v", err, names)
	}
	b, err := config.New(s, config.Options{AllowHosted: true, LookupEnv: spy})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "MINERVA_TEST_ANTHROPIC_KEY" {
		t.Fatalf("lookups %v: only the named variable may be read", names)
	}
	p := b.Profile()
	if p.Kind != "anthropic" || p.BaseURL != "https://api.anthropic.com" || p.APIVersion != "2026-10-21" || p.Thinking != "adaptive-omitted" ||
		p.AdapterVersion != "anthropic/3" || p.ReasoningEffort != "medium" || p.JSONSchemaMode != runner.SchemaModeNative || p.MaxOutputTokens != 2048 || p.Temperature != nil {
		t.Fatalf("%+v", p)
	}
}

func TestAnthropicMissingKeyIsLocalAndSanitized(t *testing.T) {
	s, _ := config.Parse([]byte(goodAnthropic))
	for _, v := range []string{"", "   "} {
		_, err := config.New(s, config.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return v, v != "" }})
		if !errors.Is(err, runner.ErrInvalid) || strings.Contains(err.Error(), "MINERVA_TEST_ANTHROPIC_KEY") {
			t.Fatalf("%q: %v", v, err)
		}
	}
	_, err := config.New(s, config.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "", false }})
	if !errors.Is(err, runner.ErrInvalid) {
		t.Fatal(err)
	}
}

// A01/A02: the settings drive the wire; the key comes only from the named variable.
func TestAnthropicNewBuildsWorkingBackend(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "poison-ambient")
	var gotKey, gotVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotVersion = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get("Anthropic-Version")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"{\"ok\":true}"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`))
	}))
	defer srv.Close()
	in := strings.Replace(goodAnthropic, `"model_revision":"",`, `"base_url":"`+srv.URL+`","model_revision":"",`, 1)
	s, err := config.Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.New(s, config.Options{AllowHosted: true, HTTPClient: srv.Client(), LookupEnv: func(string) (string, bool) { return "dummy-test-key", true }})
	if err != nil {
		t.Fatal(err)
	}
	res, err := runner.Run(t.Context(), b, runner.Request{TaskID: "t", AttemptID: "a", Input: "x", Schema: []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"additionalProperties":false}`)})
	if err != nil || res.Status != runner.StatusOK {
		t.Fatalf("%v %s/%s", err, res.Status, res.ErrorCode)
	}
	if gotKey != "dummy-test-key" || gotVersion != "2026-10-21" {
		t.Fatalf("key=%q version=%q", gotKey, gotVersion)
	}
}

// A02: every semantic field changes the fingerprint; unrelated legacy settings keep theirs.
func TestAnthropicFingerprintFieldsAndLegacyGolden(t *testing.T) {
	look := func(string) (string, bool) { return "dummy-test-key", true }
	fp := func(doc string) string {
		s, err := config.Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		b, err := config.New(s, config.Options{AllowHosted: true, LookupEnv: look})
		if err != nil {
			t.Fatal(err)
		}
		f, err := runner.Fingerprint(runner.Request{TaskID: "t", AttemptID: "a", Instructions: "i", Input: "in", Schema: []byte(`{"type":"object"}`)}, b.Profile())
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	base := fp(goodAnthropic)
	for name, doc := range map[string]string{
		"model":       strings.Replace(goodAnthropic, "claude-haiku-5-5", "claude-sonnet-5-5", 1),
		"effort":      strings.Replace(goodAnthropic, `"medium"`, `"high"`, 1),
		"max tokens":  strings.Replace(goodAnthropic, "2048", "4096", 1),
		"api version": strings.Replace(goodAnthropic, `"model_revision":"",`, `"api_version":"2026-11-01","model_revision":"",`, 1),
		"revision":    strings.Replace(goodAnthropic, `"model_revision":""`, `"model_revision":"snap-1"`, 1),
	} {
		if fp(doc) == base {
			t.Errorf("%s does not change the fingerprint", name)
		}
	}
	if fp(goodAnthropic) != base {
		t.Error("fingerprint is not deterministic")
	}
	// legacy openai-compatible profile: pinned value from before the Anthropic fields existed
	s, _ := config.Parse([]byte(good))
	b, err := config.New(s, config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = b
	legacy := runner.Profile{Kind: "openai-compatible", BaseURL: "http://127.0.0.1:1/v1", Model: "m", ModelRevision: "r", MaxOutputTokens: 100, JSONSchemaMode: runner.SchemaModeNative, AdapterVersion: "openaicompat/1"}
	got, err := runner.Fingerprint(runner.Request{TaskID: "t", AttemptID: "a", Instructions: "i", Input: "in", Schema: []byte(`{"type":"object"}`)}, legacy)
	if err != nil || got != "ef926bbe7c1a4bcc7cafe13e7639852a4e87d1eac2cc26ab9d287654742ea7e5" {
		t.Fatalf("legacy fingerprint changed: %s %v", got, err)
	}
}
