package opencode_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/cli/opencode"
	"github.com/YegorMy/minerva/runner/internal/clitest"
	"github.com/YegorMy/minerva/runner/internal/common"
)

const schema = `{"type":"object","properties":{"a":{"type":"integer"}},"required":["a"],"additionalProperties":false}`

func echo(s string) string { return "cat <<'EOF'\n" + s + "\nEOF" }

const okStream = `{"type":"step_start","part":{}}
{"type":"text","part":{"text":"{\"a\":"}}
{"type":"text","part":{"text":"1}"}}
{"type":"step_finish","part":{"reason":"stop","cost":0.002,"tokens":{"input":10,"output":5,"reasoning":2,"cache":{"read":100,"write":20}}}}`

func newB(t *testing.T, onRun string, mut func(*opencode.Config)) (*opencode.Backend, clitest.Fake) {
	t.Helper()
	f := clitest.NewFake(t, "opencode v2.2.0", onRun)
	cfg := opencode.Config{Config: common.Config{Bin: f.Bin, Model: "openai/gpt-5.1", AllowHosted: true}}
	if mut != nil {
		mut(&cfg)
	}
	b, err := opencode.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b, f
}

func req() runner.Request {
	return runner.Request{TaskID: "t", AttemptID: "a", Instructions: "Be brief.", Input: "the input", Schema: []byte(schema)}
}

func TestSuccessGoldenArgvEnvConfig(t *testing.T) {
	envfile := t.TempDir() + "/env"
	b, f := newB(t, `env > '`+envfile+`'; `+echo(okStream), nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil || res.Status != runner.StatusOK || string(res.Payload) != `{"a":1}` {
		t.Fatalf("%v %+v", err, res)
	}
	want := []string{"run", "--standalone", "--format", "json", "--model", "openai/gpt-5.1"}
	if got := f.Argv(t); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv %q", got)
	}
	if !strings.HasPrefix(f.Stdin(t), "Be brief.") || !strings.Contains(f.Stdin(t), "the input") {
		t.Fatalf("stdin %q", f.Stdin(t))
	}
	raw, _ := os.ReadFile(envfile)
	if !strings.Contains(string(raw), "OPENCODE_CONFIG_CONTENT="+opencode.DenyAllConfig) {
		t.Fatalf("config not injected:\n%s", raw)
	}
	u := res.Usage
	if *u.InputTokens != 130 || *u.OutputTokens != 5 || *u.ReasoningTokens != 2 || *u.CacheReadTokens != 100 || *u.CacheWriteTokens != 20 {
		t.Fatalf("%+v", u)
	}
	if !strings.Contains(res.Diagnostics.Detail, "cli_reported_usd_equivalent=0.002") {
		t.Fatalf("%+v", res.Diagnostics)
	}
	p := b.Profile()
	if p.Kind != "opencode-cli" || p.BaseURL != "cli:opencode" || p.JSONSchemaMode != runner.SchemaModePrompt ||
		p.AdapterVersion != "runner-opencode-cli/1;client=2.2.0;isolation=opencode-2.2.0-denyall/1" {
		t.Fatalf("%+v", p)
	}
	for _, bad := range []string{"--auto", "--server", "--session", "--continue", "--attach"} {
		for _, a := range f.Argv(t) {
			if a == bad {
				t.Fatal(bad)
			}
		}
	}
}

func TestConstruction(t *testing.T) {
	f := clitest.NewFake(t, "2.1.9", "")
	_, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: f.Bin, Model: "openai/gpt-5", AllowHosted: true}})
	if !errors.Is(err, runner.ErrUnsupported) || !strings.Contains(err.Error(), "2.1.9") {
		t.Fatalf("%v", err)
	}
	f = clitest.NewFake(t, "2.2.0", "")
	if _, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: f.Bin, Model: "openai/gpt-5"}}); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("%v", err)
	}
	for _, v := range []string{"opencode v2.2.0-beta", "opencode v2.2.01", "v2.2.0", "opencode v2.2.0 extra", "2.2.0-rc1"} {
		bad := clitest.NewFake(t, v, "")
		if _, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: bad.Bin, Model: "openai/gpt-5", AllowHosted: true}}); !errors.Is(err, runner.ErrUnsupported) {
			t.Fatalf("%q accepted: %v", v, err)
		}
	}
	bare := clitest.NewFake(t, "2.2.0", "")
	if _, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: bare.Bin, Model: "openai/gpt-5", AllowHosted: true}}); err != nil {
		t.Fatalf("bare form: %v", err)
	}
	for _, m := range []string{"google/gemini", "ollama/llama3", "gpt-5", "openai/", "openrouter/openai/gpt-5", "openai/gpt 5", "xai/grok"} {
		if _, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: f.Bin, Model: m, AllowHosted: true}}); !errors.Is(err, runner.ErrUnsupported) {
			t.Fatalf("%s: %v", m, err)
		}
	}
	for _, m := range []string{"anthropic/claude-sonnet-4-5", "openai/gpt-5#high"} {
		if _, err := opencode.New(context.Background(), opencode.Config{Config: common.Config{Bin: f.Bin, Model: m, AllowHosted: true}}); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
}

func run(t *testing.T, onRun string) runner.Result {
	t.Helper()
	b, _ := newB(t, onRun, nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestFailures(t *testing.T) {
	cases := []struct {
		name, body string
		code       runner.ErrorCode
	}{
		{"tool", echo(`{"type":"tool_use","part":{}}` + "\n" + okStream), runner.CodeToolCall},
		{"permission", echo(`{"type":"permission.asked"}` + "\n" + okStream), runner.CodeToolCall},
		{"error_event", echo(`{"type":"error","error":{"data":{"message":"PRIVATE"}}}`), runner.CodeTransport},
		{"not_json", `echo hello`, runner.CodeMalformedResponse},
		{"no_text", echo(`{"type":"step_finish","part":{}}`), runner.CodeMalformedResponse},
		{"bad_payload", echo(`{"type":"text","part":{"text":"{\"a\":\"x\"}"}}` + "\n" + `{"type":"step_finish","part":{"reason":"stop"}}`), runner.CodeSchemaViolation},
		{"exit1", `echo "PRIVATE" >&2; exit 1`, runner.CodeTransport},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := run(t, c.body)
			if res.Status != runner.StatusFailed || res.ErrorCode != c.code {
				t.Fatalf("%+v", res)
			}
			if strings.Contains(res.Diagnostics.Detail, "PRIVATE") {
				t.Fatalf("leak %q", res.Diagnostics.Detail)
			}
		})
	}
}

func TestOversize(t *testing.T) {
	b, _ := newB(t, `yes xxxxxxxxxxxxxxxx | head -c 200000; sleep 20`, func(c *opencode.Config) { c.MaxStdoutBytes = 4096 })
	if res, _ := runner.Run(context.Background(), b, req()); res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%+v", res)
	}
}

func TestTimeoutKillsGrandchild(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	b, _ := newB(t, `sleep 300 & echo $! > '`+pidfile+`'; sleep 300`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if c := b.Generate(ctx, req()); c.Status != runner.StatusUnknown {
		t.Fatalf("%+v", c)
	}
	raw, _ := os.ReadFile(pidfile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	for i := 0; i < 100 && clitest.Alive(pid); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if clitest.Alive(pid) {
		t.Fatal("grandchild survived")
	}
}

func TestCancel(t *testing.T) {
	b, _ := newB(t, `sleep 300`, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	if res, _ := runner.Run(ctx, b, req()); res.Status != runner.StatusCancelled {
		t.Fatalf("%+v", res)
	}
}

func TestEnvAllowlist(t *testing.T) {
	t.Setenv("MINERVA_SENTINEL", "leak")
	t.Setenv("OPENAI_API_KEY", "sk-leak")
	envfile := t.TempDir() + "/env"
	b, _ := newB(t, `env > '`+envfile+`'; `+echo(okStream), nil)
	runner.Run(context.Background(), b, req())
	raw, _ := os.ReadFile(envfile)
	if strings.Contains(string(raw), "leak") {
		t.Fatalf("env leaked:\n%s", raw)
	}
}

func TestDeadlineAfterStartIsUnknownNotCancelled(t *testing.T) {
	b, _ := newB(t, `sleep 300`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	res, _ := runner.Run(ctx, b, req())
	if res.Status != runner.StatusUnknown || res.ErrorCode != runner.CodeUnknownOutcome || res.Diagnostics.Detail != "deadline exceeded after dispatch" || res.Usage.InputTokens != nil {
		t.Fatalf("%+v", res)
	}
}

func TestDeadlineBeforeStartIsCancelled(t *testing.T) {
	b, f := newB(t, `sleep 300`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(5 * time.Millisecond)
	res, _ := runner.Run(ctx, b, req())
	if res.Status != runner.StatusCancelled {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(f.ArgvFile); err == nil {
		t.Fatal("process started")
	}
}
