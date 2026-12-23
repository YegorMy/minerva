package config

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

const ok = `{"provider":"omlx","base_url":"http://127.0.0.1:3999/v1","model":"m","model_revision":"r;omlx:0.7.2","tokenizer":"t","tokenizer_revision":"tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d","tokenizer_limit":8192,"max_pair_tokens":8192}`

func TestParse(t *testing.T) {
	mut := func(old, new string) string { return strings.Replace(ok, old, new, 1) }
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"valid", ok, true},
		{"unknown field", ok[:len(ok)-1] + `,"x":1}`, false},
		{"null", `null`, false},
		{"array", `[]`, false},
		{"empty", ``, false},
		{"two values", ok + ok, false},
		{"oversize", ok[:len(ok)-1] + `,"framing":"` + strings.Repeat("a", MaxFileBytes) + `"}`, false},
		{"voyage", `{"provider":"voyage","model":"rerank-2"}`, false},
		{"unknown provider", `{"provider":"x"}`, false},
		{"bad env", ok[:len(ok)-1] + `,"api_key_env":"sk-1"}`, false},
		{"userinfo", mut("127.0.0.1", "u:p@127.0.0.1"), false},
		{"query", mut("/v1", "/v1?x=1"), false},
		{"L > limit", mut(`"max_pair_tokens":8192`, `"max_pair_tokens":8193`), false},
		{"L zero", mut(`"max_pair_tokens":8192`, `"max_pair_tokens":0`), false},
		{"no tokenizer rev", mut(`"tokenizer_revision":"tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d",`, ``), false},
		{"cap fields gone", ok[:len(ok)-1] + `,"max_doc_bytes":1}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.in))
			if (err == nil) != c.ok {
				t.Fatalf("err %v", err)
			}
			if err != nil && !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("not ErrInvalid: %v", err)
			}
		})
	}
}

func TestReadExample(t *testing.T) {
	s, err := Read(filepath.Join("..", "..", "testdata", "rerank", "bge-reranker-omlx.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Hosted() {
		t.Fatal("loopback example must not be hosted")
	}
	r, err := New(s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Profile().ID != "9fb994eb1bedbffdc900f64f1c4284eb2b575d5e13edb7c444e6c9ffc1f1c068" {
		t.Fatalf("profile ID changed: %s", r.Profile().ID)
	}
	if err := r.Profile().Validate(); err != nil || r.Profile().MaxPairTokens != 8192 {
		t.Fatalf("%v %+v", err, r.Profile())
	}
	dir := t.TempDir()
	if _, err := Read(dir); err == nil {
		t.Fatal("directory must fail")
	}
	if _, err := Read(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing must fail")
	}
	p := filepath.Join(dir, "s.json")
	os.WriteFile(p, []byte(ok), 0o600)
	if _, err := Read(p); err != nil {
		t.Fatal(err)
	}
}

func TestHostedGuardBeforeEnvLookup(t *testing.T) {
	for _, base := range []string{"https://rerank.example.com/v1", "http://10.0.0.5:3999/v1", "http://[::1]x/v1"} {
		s := Settings{Provider: "omlx", BaseURL: base, Model: "m", ModelRevision: "r;omlx:0.7.2", Tokenizer: "t", TokenizerRevision: "tokenizer.json-sha256:5df1f55d60c9705a501ab9a75550728625740741fe4be308dac4806c16b7d51d", TokenizerLimit: 8192, MaxPairTokens: 8192, APIKeyEnv: "SECRET_ENV"}
		if base == "http://[::1]x/v1" {
			if s.Validate() == nil {
				t.Fatal("malformed url accepted")
			}
			continue
		}
		if !s.Hosted() {
			t.Fatalf("%s should be hosted", base)
		}
		looked := false
		_, err := New(s, Options{LookupEnv: func(string) (string, bool) { looked = true; return "k", true }})
		if !errors.Is(err, ErrHosted) || looked {
			t.Fatalf("%s: err %v looked %v", base, err, looked)
		}
		if _, err := New(s, Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "k", true }}); err != nil {
			t.Fatal(err)
		}
	}
	for _, base := range []string{"http://localhost:1/v1", "http://127.0.0.1:1/v1", "http://[::1]:1/v1"} {
		s := Settings{Provider: "omlx", BaseURL: base}
		if s.Hosted() {
			t.Fatalf("%s should be local", base)
		}
	}
}

func TestNewMissingEnvSanitized(t *testing.T) {
	s, _ := Parse([]byte(ok))
	s.APIKeyEnv = "SOME_KEY"
	_, err := New(s, Options{LookupEnv: func(string) (string, bool) { return "", false }})
	if !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("%v", err)
	}
}

func TestNewMakesNoRequest(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	s, _ := Parse([]byte(strings.Replace(ok, "http://127.0.0.1:3999", srv.URL, 1)))
	if _, err := New(s, Options{}); err != nil || hits != 0 {
		t.Fatalf("%v hits %d", err, hits)
	}
}

func TestNewRejectsUnauditedCombos(t *testing.T) {
	for _, in := range []string{
		strings.Replace(ok, `"tokenizer_limit":8192`, `"tokenizer_limit":16384`, 1),
		strings.Replace(ok, `"framing":`, `"framing":`, 1)[:len(ok)-1] + `,"framing":"unsupported/9"}`,
		strings.Replace(ok, "omlx:0.7.2", "omlx:0.8.0", 1),
	} {
		s, err := Parse([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(s, Options{}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("want rejection: %v", err)
		}
	}
}

func TestRuntimeSegmentExact(t *testing.T) {
	for rev, want := range map[string]bool{
		"r;omlx:0.7.2": true, "r;omlx:0.7.20": false, "r;omlx:0.7.2-custom": false,
		"r;omlx:0.7.2;omlx:0.7.2": false, "r;omlx:0.7.2;omlx:0.8.0": false, "r": false,
	} {
		s, err := Parse([]byte(strings.Replace(ok, "r;omlx:0.7.2", rev, 1)))
		if err != nil {
			t.Fatal(err)
		}
		_, err = New(s, Options{})
		if (err == nil) != want {
			t.Fatalf("%q: %v", rev, err)
		}
	}
}

func TestReadInfinityExample(t *testing.T) {
	s, err := Read(filepath.Join("..", "..", "testdata", "rerank", "bge-reranker-infinity.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Hosted() {
		t.Fatal("loopback example must not be hosted")
	}
	r, err := New(s, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p := r.Profile(); p.Provider != "http" || p.MaxPairTokens != 8000 {
		t.Fatalf("%+v", p)
	}
	s.BaseURL = "http://10.0.0.5:7997"
	if _, err := New(s, Options{}); !errors.Is(err, ErrHosted) {
		t.Fatalf("remote address: %v", err)
	}
}
