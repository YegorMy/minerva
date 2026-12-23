package config_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/config"
	"github.com/YegorMy/minerva/runner/internal/clitest"
)

func TestExampleCLIConfigsParse(t *testing.T) {
	for _, n := range []string{"claude-haiku-cli", "codex-cli", "opencode-cli"} {
		s, err := config.Read(filepath.Join("..", "..", "testdata", "runner", n+".example.json"))
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		if !s.Hosted() {
			t.Fatalf("%s must be hosted", n)
		}
		if _, err := config.New(s, config.Options{}); !errors.Is(err, runner.ErrHosted) {
			t.Fatalf("%s: %v", n, err)
		}
	}
}

func cli(provider, extra string) string {
	return `{"provider":"` + provider + `","binary_path":"/x/bin","model":"m","model_revision":"r"` + extra + `}`
}

func TestCLIValidation(t *testing.T) {
	tests := []struct{ name, in string }{
		{"relative path", strings.Replace(cli("claude-cli", ""), "/x/bin", "bin", 1)},
		{"base_url", cli("claude-cli", `,"base_url":"https://a.b"`)},
		{"api key env", cli("codex-cli", `,"api_key_env":"K"`)},
		{"max tokens", cli("claude-cli", `,"max_output_tokens":10`)},
		{"temperature", cli("claude-cli", `,"temperature":0`)},
		{"opencode native", cli("opencode-cli", `,"schema_mode":"native"`)},
		{"opencode default", cli("opencode-cli", ``)},
		{"bad mode", cli("claude-cli", `,"schema_mode":"none"`)},
		{"bad timeout", cli("claude-cli", `,"timeout":"forever"`)},
		{"no revision", `{"provider":"claude-cli","binary_path":"/x/bin","model":"m"}`},
		{"unknown field", cli("claude-cli", `,"args":["--x"]`)},
	}
	for _, tc := range tests {
		if _, err := config.Parse([]byte(tc.in)); !errors.Is(err, runner.ErrInvalid) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if _, err := config.Parse([]byte(cli("claude-cli", `,"schema_mode":"prompt","timeout":"90s"`))); err != nil {
		t.Fatal(err)
	}
}

func TestNewCLIWithFake(t *testing.T) {
	f := clitest.NewFake(t, "2.1.319 (Claude Code)", "")
	in := strings.Replace(cli("claude-cli", ""), "/x/bin", f.Bin, 1)
	s, err := config.Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.New(s, config.Options{AllowHosted: true})
	if err != nil || b.Profile().Kind != "claude-cli" || b.Profile().Temperature != nil || b.Profile().MaxOutputTokens != 0 {
		t.Fatalf("%v %+v", err, b)
	}
	bad := clitest.NewFake(t, "9.9.9", "")
	s.BinaryPath = bad.Bin
	if _, err := config.New(s, config.Options{AllowHosted: true}); !errors.Is(err, runner.ErrUnsupported) {
		t.Fatalf("%v", err)
	}
}
