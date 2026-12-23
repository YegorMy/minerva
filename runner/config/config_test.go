package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/config"
	"github.com/YegorMy/minerva/runner/openaicompat"
)

const good = `{"provider":"openai-compatible","base_url":"http://127.0.0.1:3999/v1","model":"m","model_revision":"r","temperature":0,"max_output_tokens":10,"schema_mode":"native","api_key_env":""}`

func TestBatchProfileUsesSeparateIdentityAndHostedGate(t *testing.T) {
	raw := strings.Replace(good, config.ProviderOpenAICompatible, config.ProviderOpenAIBatch, 1)
	s, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.New(s, config.Options{})
	if err != nil || b.Profile().Kind != openaicompat.BatchKind || b.Profile().AdapterVersion != openaicompat.BatchAdapterVersion {
		t.Fatalf("%v", err)
	}
	if _, err = config.Parse([]byte(strings.Replace(raw, `"native"`, `"prompt"`, 1))); err == nil {
		t.Fatal("batch prompt mode accepted")
	}
	s.BaseURL, s.APIKeyEnv = "https://api.openai.com/v1", "KEY"
	lookups := 0
	_, err = config.New(s, config.Options{LookupEnv: func(string) (string, bool) { lookups++; return "key", true }})
	if !errors.Is(err, config.ErrHosted) || lookups != 0 {
		t.Fatal("hosted gate after lookup")
	}
}

func TestExampleFile(t *testing.T) {
	s, err := config.Read("../../testdata/runner/omlx-chat.example.json")
	if err != nil || s.Hosted() {
		t.Fatalf("%v %+v", err, s)
	}
	b, err := config.New(s, config.Options{})
	if err != nil || b.Profile().Model != s.Model {
		t.Fatalf("%v", err)
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want error
	}{
		{"good", good, nil},
		{"unknown field", strings.Replace(good, `"model":"m"`, `"model":"m","extra":1`, 1), runner.ErrInvalid},
		{"trailing", good + ` {}`, runner.ErrInvalid},
		{"null", `null`, runner.ErrInvalid},
		{"array", `[]`, runner.ErrInvalid},
		{"empty", ``, runner.ErrInvalid},
		{"oversize", good + strings.Repeat(" ", config.MaxFileBytes), runner.ErrInvalid},
		{"no temperature", strings.Replace(good, `"temperature":0,`, ``, 1), nil},
		{"null temperature", strings.Replace(good, `"temperature":0`, `"temperature":null`, 1), nil},
		{"max_completion_tokens", strings.Replace(good, `"temperature":0,`, `"token_limit_param":"max_completion_tokens","reasoning_effort":"low",`, 1), nil},
		{"bad token param", strings.Replace(good, `"temperature":0,`, `"token_limit_param":"max_output",`, 1), runner.ErrInvalid},
		{"bad effort", strings.Replace(good, `"temperature":0,`, `"reasoning_effort":"Low!",`, 1), runner.ErrInvalid},
		{"temperature high", strings.Replace(good, `"temperature":0`, `"temperature":2.5`, 1), runner.ErrInvalid},
		{"no schema mode", strings.Replace(good, `"schema_mode":"native",`, ``, 1), runner.ErrInvalid},
		{"bad schema mode", strings.Replace(good, `"native"`, `"yes"`, 1), runner.ErrInvalid},
		{"old bool field", strings.Replace(good, `"schema_mode":"native"`, `"supports_json_schema":true`, 1), runner.ErrInvalid},
		{"no tokens", strings.Replace(good, `"max_output_tokens":10`, `"max_output_tokens":0`, 1), runner.ErrInvalid},
		{"no revision", strings.Replace(good, `"model_revision":"r"`, `"model_revision":""`, 1), runner.ErrInvalid},
		{"creds in url", strings.Replace(good, `127.0.0.1`, `u:p@127.0.0.1`, 1), runner.ErrInvalid},
		{"key not a name", strings.Replace(good, `"api_key_env":""`, `"api_key_env":"sk-abc def"`, 1), runner.ErrInvalid},
		{"claude cli", strings.Replace(good, `openai-compatible`, `claude`, 1), runner.ErrInvalid},
		{"codex cli", strings.Replace(good, `openai-compatible`, `codex`, 1), runner.ErrInvalid},
		{"opencode cli", strings.Replace(good, `openai-compatible`, `opencode`, 1), runner.ErrInvalid},
		{"other provider", strings.Replace(good, `openai-compatible`, `voyage`, 1), runner.ErrInvalid},
	}
	for _, tc := range tests {
		_, err := config.Parse([]byte(tc.in))
		if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestReadNotRegular(t *testing.T) {
	if _, err := config.Read(t.TempDir()); !errors.Is(err, runner.ErrInvalid) {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "s.json")
	os.WriteFile(p, []byte(good), 0o600)
	if _, err := config.Read(p); err != nil {
		t.Fatal(err)
	}
}

func TestHostedGuardBeforeEnvLookup(t *testing.T) {
	for _, url := range []string{"https://api.example.com/v1", "http://10.0.0.5:8000/v1", "http://localhost.evil.com/v1", "http://[::2]/v1"} {
		s, err := config.Parse([]byte(strings.Replace(strings.Replace(good, "http://127.0.0.1:3999/v1", url, 1), `"api_key_env":""`, `"api_key_env":"MY_KEY"`, 1)))
		if err != nil || !s.Hosted() {
			t.Fatalf("%s: err=%v hosted=%v", url, err, s.Hosted())
		}
		lookups := 0
		spy := func(string) (string, bool) { lookups++; return "k", true }
		_, err = config.New(s, config.Options{LookupEnv: spy})
		if !errors.Is(err, runner.ErrHosted) || !errors.Is(err, config.ErrHosted) || lookups != 0 {
			t.Fatalf("%s: err=%v lookups=%d", url, err, lookups)
		}
		if _, err = config.New(s, config.Options{AllowHosted: true, LookupEnv: spy}); err != nil || lookups != 1 {
			t.Fatalf("%s: err=%v lookups=%d", url, err, lookups)
		}
	}
	for _, url := range []string{"http://127.0.0.1:1/v1", "https://localhost/v1", "http://[::1]:1/v1"} {
		s, _ := config.Parse([]byte(strings.Replace(good, "http://127.0.0.1:3999/v1", url, 1)))
		if s.Hosted() {
			t.Errorf("%s should be local", url)
		}
	}
}

func TestNewMissingKeyIsSanitized(t *testing.T) {
	s, _ := config.Parse([]byte(strings.Replace(good, `"api_key_env":""`, `"api_key_env":"MY_KEY"`, 1)))
	_, err := config.New(s, config.Options{LookupEnv: func(string) (string, bool) { return "", false }})
	if !errors.Is(err, runner.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestOpenAIExampleFile(t *testing.T) {
	s, err := config.Read("../../testdata/runner/openai-gpt6-luna.example.json")
	if err != nil || !s.Hosted() || s.Temperature != nil {
		t.Fatalf("%v %+v", err, s)
	}
	if _, err := config.New(s, config.Options{LookupEnv: func(string) (string, bool) { return "k", true }}); !errors.Is(err, runner.ErrHosted) {
		t.Fatal(err)
	}
	b, err := config.New(s, config.Options{AllowHosted: true, LookupEnv: func(string) (string, bool) { return "k", true }})
	if err != nil {
		t.Fatal(err)
	}
	p := b.Profile()
	if p.TokenLimitParam != "max_completion_tokens" || p.ReasoningEffort != "low" || p.Temperature != nil {
		t.Fatalf("%+v", p)
	}
}
