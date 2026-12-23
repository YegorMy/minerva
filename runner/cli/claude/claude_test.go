package claude_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/cli/claude"
	"github.com/YegorMy/minerva/runner/internal/clitest"
	"github.com/YegorMy/minerva/runner/internal/common"
)

const schema = `{"type":"object","properties":{"a":{"type":"integer"}},"required":["a"],"additionalProperties":false}`

const okJSON = `{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"a":1},"stop_reason":"end_turn","total_cost_usd":0.0123,"num_turns":2,"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":20},"modelUsage":{"claude-sonnet-x":{"inputTokens":10}},"permission_denials":[]}`

func newB(t *testing.T, onRun string, mut func(*claude.Config)) (*claude.Backend, clitest.Fake) {
	t.Helper()
	f := clitest.NewFake(t, "2.1.319 (Claude Code)", onRun)
	cfg := claude.Config{Config: common.Config{Bin: f.Bin, Model: "sonnet", AllowHosted: true}}
	if mut != nil {
		mut(&cfg)
	}
	b, err := claude.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b, f
}

func req() runner.Request {
	return runner.Request{TaskID: "t", AttemptID: "a", Instructions: "Be brief.", Input: "the input", Schema: []byte(schema)}
}

func echo(s string) string { return "cat <<'EOF'\n" + s + "\nEOF" }

func TestSuccessAndGoldenArgv(t *testing.T) {
	b, f := newB(t, echo(okJSON), nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil || res.Status != runner.StatusOK || string(res.Payload) != `{"a":1}` {
		t.Fatalf("%v %+v", err, res)
	}
	want := []string{"-p", "--safe-mode", "--output-format", "json", "--model", "sonnet", "--system-prompt", "Be brief.",
		"--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands",
		"--permission-mode", "dontAsk", "--permission-prompts", "none", "--no-session-persistence", "--no-chrome",
		"--json-schema", schema}
	if got := f.Argv(t); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
	if f.Stdin(t) != "the input" {
		t.Fatalf("stdin %q", f.Stdin(t))
	}
	u := res.Usage
	if *u.InputTokens != 130 || *u.OutputTokens != 5 || *u.CacheReadTokens != 100 || *u.CacheWriteTokens != 20 || u.ProviderRequests != nil || u.Cost.Source != runner.CostUnknown {
		t.Fatalf("%+v", u)
	}
	if !strings.Contains(res.Diagnostics.Detail, "cli_reported_usd_equivalent=0.0123") || res.Backend.ActualModel != "claude-sonnet-x" {
		t.Fatalf("%+v", res)
	}
	p := b.Profile()
	if p.Kind != "claude-cli" || p.BaseURL != "cli:claude" || p.JSONSchemaMode != runner.SchemaModeNative ||
		p.AdapterVersion != "runner-claude-cli/1;client=2.1.319;isolation=claude-2.1.319-safe/1" {
		t.Fatalf("%+v", p)
	}
}

func TestEmptyInstructionsUseReplacementPrompt(t *testing.T) {
	b, f := newB(t, echo(okJSON), nil)
	r := req()
	r.Instructions = ""
	if res, _ := runner.Run(context.Background(), b, r); res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	got := f.Argv(t)
	for i, a := range got {
		if a == "--system-prompt" && strings.TrimSpace(got[i+1]) == "" {
			t.Fatal("empty system prompt would keep the default prompt")
		}
	}
}

func TestConstruction(t *testing.T) {
	f := clitest.NewFake(t, "2.1.320 (Claude Code)", "")
	_, err := claude.New(context.Background(), claude.Config{Config: common.Config{Bin: f.Bin, Model: "m", AllowHosted: true}})
	if !errors.Is(err, runner.ErrUnsupported) || !strings.Contains(err.Error(), "2.1.320") {
		t.Fatalf("%v", err)
	}
	f = clitest.NewFake(t, "2.1.319", "")
	if _, err := claude.New(context.Background(), claude.Config{Config: common.Config{Bin: f.Bin, Model: "m"}}); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("%v", err)
	}
	if _, err := claude.New(context.Background(), claude.Config{Config: common.Config{Bin: "claude", Model: "m", AllowHosted: true}}); !errors.Is(err, runner.ErrUnsupported) {
		t.Fatalf("%v", err)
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
		status     runner.Status
		code       runner.ErrorCode
	}{
		{"is_error", echo(`{"type":"result","subtype":"success","is_error":true,"result":"boom"}`), runner.StatusFailed, runner.CodeTransport},
		{"max_turns", echo(`{"type":"result","subtype":"error_max_turns","is_error":true}`), runner.StatusFailed, runner.CodeToolCall},
		{"struct_retries", echo(`{"type":"result","subtype":"error_max_structured_output_retries","is_error":true}`), runner.StatusFailed, runner.CodeSchemaViolation},
		{"tool_denied", echo(`{"type":"result","subtype":"success","is_error":false,"structured_output":{"a":1},"permission_denials":[{"tool_name":"Bash"}]}`), runner.StatusFailed, runner.CodeToolCall},
		{"refusal", echo(`{"type":"result","subtype":"success","is_error":false,"stop_reason":"refusal"}`), runner.StatusFailed, runner.CodeRefusal},
		{"no_structured", echo(`{"type":"result","subtype":"success","is_error":false,"result":"text"}`), runner.StatusFailed, runner.CodeMalformedResponse},
		{"garbage", `echo not-json`, runner.StatusFailed, runner.CodeMalformedResponse},
		{"duplicate_member", echo(`{"type":"result","type":"result","subtype":"success","structured_output":{"a":1}}`), runner.StatusFailed, runner.CodeMalformedResponse},
		{"trailing", echo(okJSON + "\n" + okJSON), runner.StatusFailed, runner.CodeMalformedResponse},
		{"schema_violation", echo(`{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","structured_output":{"a":"x"}}`), runner.StatusFailed, runner.CodeSchemaViolation},
		{"exit1", `echo "PRIVATE conversation text" >&2; exit 3`, runner.StatusFailed, runner.CodeTransport},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := run(t, c.body)
			if res.Status != c.status || res.ErrorCode != c.code {
				t.Fatalf("%+v", res)
			}
			if strings.Contains(res.Diagnostics.Detail, "PRIVATE") {
				t.Fatalf("stderr leaked: %q", res.Diagnostics.Detail)
			}
		})
	}
}

func TestExitFailureReportsStderrFingerprintOnly(t *testing.T) {
	res := run(t, `echo "PRIVATE conversation text" >&2; exit 3`)
	d := res.Diagnostics.Detail
	if !strings.Contains(d, "exit=3") || !strings.Contains(d, "stderr_bytes=26") || strings.Contains(d, "PRIVATE") {
		t.Fatalf("%q", d)
	}
}

func TestOversizeStdout(t *testing.T) {
	b, _ := newB(t, `yes xxxxxxxxxxxxxxxx | head -c 200000; sleep 20`, func(c *claude.Config) { c.MaxStdoutBytes = 4096 })
	res, _ := runner.Run(context.Background(), b, req())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%+v", res)
	}
}

func TestMaxOutputTokensUnsupportedNoProcess(t *testing.T) {
	b, f := newB(t, echo(okJSON), nil)
	r := req()
	r.Limits.MaxOutputTokens = 100
	res, _ := runner.Run(context.Background(), b, r)
	if res.ErrorCode != runner.CodeUnsupported || *res.Usage.ProviderRequests != 0 {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(f.ArgvFile); err == nil {
		t.Fatal("process was started")
	}
}

func TestTimeoutKillsGrandchildAndIsUnknown(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	b, _ := newB(t, `sleep 300 & echo $! > '`+pidfile+`'; sleep 300`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	c := b.Generate(ctx, req())
	if c.Status != runner.StatusUnknown || c.ErrorCode != runner.CodeUnknownOutcome {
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

func TestCancelViaRun(t *testing.T) {
	b, _ := newB(t, `sleep 300`, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	res, _ := runner.Run(ctx, b, req())
	if res.Status != runner.StatusCancelled {
		t.Fatalf("%+v", res)
	}
}

func TestEnvAllowlist(t *testing.T) {
	t.Setenv("MINERVA_SENTINEL", "leak")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-leak")
	dir := t.TempDir()
	envfile := dir + "/env"
	b, _ := newB(t, `env > '`+envfile+`'; `+echo(okJSON), nil)
	if res, _ := runner.Run(context.Background(), b, req()); res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	raw, _ := os.ReadFile(envfile)
	if strings.Contains(string(raw), "leak") || strings.Contains(string(raw), "MINERVA_SENTINEL") || strings.Contains(string(raw), "ANTHROPIC_API_KEY") {
		t.Fatalf("env leaked:\n%s", raw)
	}
	b, _ = newB(t, `env > '`+envfile+`'; `+echo(okJSON), func(c *claude.Config) { c.PassEnv = []string{"ANTHROPIC_API_KEY"} })
	runner.Run(context.Background(), b, req())
	raw, _ = os.ReadFile(envfile)
	if !strings.Contains(string(raw), "ANTHROPIC_API_KEY=sk-ant-leak") {
		t.Fatal("PassEnv not honoured")
	}
}

func TestPromptMode(t *testing.T) {
	body := echo(`{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","result":"{\"a\":1}","usage":{"input_tokens":1,"output_tokens":1}}`)
	b, f := newB(t, body, func(c *claude.Config) { c.SchemaMode = runner.SchemaModePrompt })
	res, _ := runner.Run(context.Background(), b, req())
	if res.Status != runner.StatusOK || string(res.Payload) != `{"a":1}` {
		t.Fatalf("%+v", res)
	}
	for _, a := range f.Argv(t) {
		if a == "--json-schema" {
			t.Fatal("prompt mode must not pass --json-schema")
		}
	}
	if !strings.Contains(strings.Join(f.Argv(t), "\n"), `JSON Schema`) || b.Profile().JSONSchemaMode != runner.SchemaModePrompt {
		t.Fatalf("%q", f.Argv(t))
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
