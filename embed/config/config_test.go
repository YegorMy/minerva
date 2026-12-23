package config

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva/model"
)

const okOpenAI = `{"provider":"openai-compatible","base_url":"http://127.0.0.1:3999/v1","model":"m","model_revision":"r","dimensions":4,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000}`

func TestParseAndValidate(t *testing.T) {
	big := okOpenAI[:len(okOpenAI)-1] + `,"query_prep":"` + strings.Repeat("a", MaxFileBytes) + `"}`
	mut := func(old, new string) string { return strings.Replace(okOpenAI, old, new, 1) }
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"valid openai", okOpenAI, true},
		{"valid voyage", `{"provider":"voyage","model":"voyage-4","dimensions":1024,"api_key_env":"K"}`, true},
		{"unknown field", okOpenAI[:len(okOpenAI)-1] + `,"x":1}`, false},
		{"null", `null`, false},
		{"array", `[]`, false},
		{"empty", ``, false},
		{"two values", okOpenAI + okOpenAI, false},
		{"oversize", big, false},
		{"bad env name", okOpenAI[:len(okOpenAI)-1] + `,"api_key_env":"sk-1"}`, false},
		{"userinfo", mut("127.0.0.1", "u:p@127.0.0.1"), false},
		{"query", mut("/v1", "/v1?x=1"), false},
		{"fragment", mut("/v1", "/v1#f"), false},
		{"bad scheme", mut("http:", "ftp:"), false},
		{"voyage extra", `{"provider":"voyage","model":"voyage-4","dimensions":4,"base_url":"https://x"}`, false},
		{"voyage no model", `{"provider":"voyage","dimensions":4}`, false},
		{"unknown provider", `{"provider":"x"}`, false},
		{"zero dims", mut(`"dimensions":4`, `"dimensions":0`), false},
		{"neg max tokens", mut(`"max_tokens":8192`, `"max_tokens":-1`), false},
		{"zero max runes", mut(`"max_input_runes":4000`, `"max_input_runes":0`), false},
		{"neg truncation", mut(`"max_tokens"`, `"truncation_tokens":-1,"max_tokens"`), false},
		{"concurrency", mut(`"max_tokens"`, `"concurrency":16,"max_tokens"`), true},
		{"neg concurrency", mut(`"max_tokens"`, `"concurrency":-1,"max_tokens"`), false},
		{"big concurrency", mut(`"max_tokens"`, `"concurrency":17,"max_tokens"`), false},
		{"voyage concurrency", `{"provider":"voyage","model":"voyage-4","dimensions":4,"concurrency":2}`, false},
		{"no revision", mut(`"model_revision":"r",`, ``), false},
		{"no tokenizer", mut(`"tokenizer":"t",`, ``), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.in))
			if c.ok != (err == nil) {
				t.Fatalf("err=%v", err)
			}
			if err != nil {
				if !errors.Is(err, model.ErrInvalid) {
					t.Fatalf("not ErrInvalid: %v", err)
				}
				for _, leak := range []string{"127.0.0.1", "u:p", "3999"} {
					if strings.Contains(err.Error(), leak) {
						t.Fatalf("error leaks %q: %v", leak, err)
					}
				}
			}
		})
	}
}

func TestReadFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(okOpenAI), 0600)
	if _, err := Read(p); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(filepath.Join(t.TempDir(), "missing.json")); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Read(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestHostedMatrix(t *testing.T) {
	oa := func(u string) Settings { return Settings{Provider: ProviderOpenAICompatible, BaseURL: u} }
	cases := map[string]struct {
		s    Settings
		want bool
	}{
		"localhost":    {oa("http://localhost:1/v1"), false},
		"127.0.0.1":    {oa("http://127.0.0.1:1/v1"), false},
		"127.5.5.5":    {oa("http://127.5.5.5/v1"), false},
		"ipv6 loop":    {oa("http://[::1]:1/v1"), false},
		"remote host":  {oa("https://api.example.com/v1"), true},
		"remote ip":    {oa("http://10.0.0.1/v1"), true},
		"voyage":       {Settings{Provider: ProviderVoyage}, true},
		"empty prov":   {Settings{BaseURL: "http://127.0.0.1/v1"}, true},
		"unknown prov": {Settings{Provider: "x", BaseURL: "http://127.0.0.1/v1"}, true},
		"malformed":    {oa("http://[::1"), true},
		"empty url":    {oa(""), true},
		"bad scheme":   {oa("ftp://127.0.0.1/v1"), true},
		"userinfo":     {oa("http://u:p@127.0.0.1/v1"), true},
		"lookalike":    {oa("http://127.0.0.1.example.com/v1"), true},
	}
	for n, c := range cases {
		if got := c.s.Hosted(); got != c.want {
			t.Errorf("%s: Hosted=%v want %v", n, got, c.want)
		}
	}
}

func TestNewHostedGuardBeforeEnvAndNoHTTP(t *testing.T) {
	var lookups, hits atomic.Int64
	lookup := func(string) (string, bool) { lookups.Add(1); return "dummy", true }
	for _, in := range []string{
		`{"provider":"voyage","model":"voyage-4","dimensions":4,"api_key_env":"K"}`,
		`{"provider":"openai-compatible","base_url":"https://api.example.com/v1","model":"m","model_revision":"r","dimensions":4,"tokenizer":"t","max_tokens":8192,"max_input_runes":4000,"api_key_env":"K"}`,
	} {
		s, err := Parse([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(s, Options{LookupEnv: lookup}); !errors.Is(err, ErrHosted) {
			t.Fatalf("want ErrHosted, got %v", err)
		}
	}
	if lookups.Load() != 0 {
		t.Fatalf("env looked up %d times before the guard", lookups.Load())
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	s, err := Parse([]byte(strings.Replace(okOpenAI, "http://127.0.0.1:3999", srv.URL, 1)))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(s, Options{LookupEnv: lookup, HTTPClient: srv.Client()})
	if err != nil || e == nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatal("New made an HTTP request")
	}
	// Invalid settings never reach the adapter.
	if _, err := New(Settings{}, Options{AllowHosted: true}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
}

// The pinned IDs were computed from the CLI before this package existed. A change here
// makes existing owner indexes incompatible.
func TestShippedExampleProfileIDsArePinned(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "embedding")
	env := func(k string) (string, bool) { return "dummy", true }
	for file, want := range map[string]string{
		"bge-m3-omlx.example.json": "d9e324fbd0ccf68c5d2a3bc06ef886078814dd240e93a965c3a6873c6dcebc82",
		"voyage-4.example.json":    "69e1c6bce8eb95fc4c675b861bbabfeb9eb8fc7ef5689ee40b7dcbf18d5667fd",
	} {
		s, err := Read(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		e, err := New(s, Options{AllowHosted: true, LookupEnv: env})
		if err != nil {
			t.Fatal(err)
		}
		if got := e.Profile().ID; got != want {
			t.Errorf("%s: profile id %s want %s", file, got, want)
		}
	}
}
