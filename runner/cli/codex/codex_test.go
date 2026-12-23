package codex_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/cli/codex"
	"github.com/YegorMy/minerva/runner/internal/clitest"
	"github.com/YegorMy/minerva/runner/internal/common"
)

const schema = `{"type":"object","properties":{"a":{"type":"integer"}},"required":["a"],"additionalProperties":false}`

func echo(s string) string { return "cat <<'EOF'\n" + s + "\nEOF" }

const okStream = `{"type":"thread.started","thread_id":"t"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i0","type":"reasoning","text":"thinking"}}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"a\":1}"}}
{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":100,"output_tokens":7,"reasoning_output_tokens":3}}`

func newB(t *testing.T, onRun string, mut func(*codex.Config)) (*codex.Backend, clitest.Fake) {
	t.Helper()
	f := clitest.NewFake(t, "codex-cli 0.164.0", onRun)
	cfg := codex.Config{Config: common.Config{Bin: f.Bin, Model: "gpt-5.1", AllowHosted: true}}
	if mut != nil {
		mut(&cfg)
	}
	b, err := codex.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b, f
}

func req() runner.Request {
	return runner.Request{TaskID: "t", AttemptID: "a", Instructions: "Be brief.", Input: "the input", Schema: []byte(schema)}
}

func TestSuccessGoldenArgvAndSchemaFile(t *testing.T) {
	copyTo := t.TempDir() + "/schema-copy"
	b, f := newB(t, `cp output-schema.json '`+copyTo+`'; `+echo(okStream), nil)
	res, err := runner.Run(context.Background(), b, req())
	if err != nil || res.Status != runner.StatusOK || string(res.Payload) != `{"a":1}` {
		t.Fatalf("%v %+v", err, res)
	}
	got := f.Argv(t)
	if !strings.HasSuffix(got[11], "/output-schema.json") || got[10] != "--output-schema" {
		t.Fatalf("%q", got)
	}
	got[11] = "<WORKDIR>/output-schema.json"
	want := []string{"exec", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--skip-git-repo-check",
		"--sandbox", "read-only", "--color", "never", "--json", "--output-schema", "<WORKDIR>/output-schema.json",
		"--model", "gpt-5.1", "-c", `web_search="disabled"`, "-"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
	if f.Stdin(t) != "Be brief.\n\n---\n\nthe input" {
		t.Fatalf("stdin %q", f.Stdin(t))
	}
	if raw, _ := os.ReadFile(copyTo); string(raw) != schema {
		t.Fatalf("schema file %q", raw)
	}
	u := res.Usage
	if *u.InputTokens != 120 || *u.CacheReadTokens != 100 || *u.OutputTokens != 7 || *u.ReasoningTokens != 3 || u.ProviderRequests != nil {
		t.Fatalf("%+v", u)
	}
	p := b.Profile()
	if p.Kind != "codex-cli" || p.BaseURL != "cli:codex" || p.AdapterVersion != "runner-codex-cli/1;client=0.164.0;isolation=codex-0.164.0-readonly/1" {
		t.Fatalf("%+v", p)
	}
}

func TestConstruction(t *testing.T) {
	f := clitest.NewFake(t, "codex-cli 0.165.0", "")
	_, err := codex.New(context.Background(), codex.Config{Config: common.Config{Bin: f.Bin, Model: "gpt-5", AllowHosted: true}})
	if !errors.Is(err, runner.ErrUnsupported) || !strings.Contains(err.Error(), "0.165.0") {
		t.Fatalf("%v", err)
	}
	f = clitest.NewFake(t, "codex-cli 0.164.0", "")
	if _, err := codex.New(context.Background(), codex.Config{Config: common.Config{Bin: f.Bin, Model: "gpt-5"}}); !errors.Is(err, runner.ErrHosted) {
		t.Fatalf("%v", err)
	}
	for _, m := range []string{"claude-sonnet", "anthropic/claude", "openai/gpt-5", "llama3"} {
		if _, err := codex.New(context.Background(), codex.Config{Config: common.Config{Bin: f.Bin, Model: m, AllowHosted: true}}); !errors.Is(err, runner.ErrUnsupported) {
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
	item := func(typ string) string {
		return `{"type":"item.completed","item":{"id":"x","type":"` + typ + `"}}` + "\n" + okStream
	}
	cases := []struct {
		name, body string
		code       runner.ErrorCode
	}{
		{"command", echo(item("command_execution")), runner.CodeToolCall},
		{"file_change", echo(item("file_change")), runner.CodeToolCall},
		{"mcp", echo(item("mcp_tool_call")), runner.CodeToolCall},
		{"web", echo(item("web_search")), runner.CodeToolCall},
		{"turn_failed", echo(`{"type":"turn.started"}` + "\n" + `{"type":"turn.failed","error":{"message":"PRIVATE text"}}`), runner.CodeTransport},
		{"error_event", echo(`{"type":"error","message":"PRIVATE text"}`), runner.CodeTransport},
		{"not_jsonl", `echo hello`, runner.CodeMalformedResponse},
		{"no_completed", echo(`{"type":"item.completed","item":{"type":"agent_message","text":"{}"}}`), runner.CodeMalformedResponse},
		{"no_message", echo(`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`), runner.CodeMalformedResponse},
		{"bad_json_text", echo(strings.Replace(okStream, `{\"a\":1}`, `not json`, 1)), runner.CodeMalformedJSON},
		{"exit2", `echo "PRIVATE text" >&2; exit 2`, runner.CodeTransport},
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

func TestToolItemKeepsReportedUsage(t *testing.T) {
	res := run(t, echo(`{"type":"item.started","item":{"type":"command_execution"}}`+"\n"+okStream))
	if res.ErrorCode != runner.CodeToolCall || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 7 {
		t.Fatalf("%+v", res)
	}
}

func TestOversize(t *testing.T) {
	b, _ := newB(t, `yes xxxxxxxxxxxxxxxx | head -c 200000; sleep 20`, func(c *codex.Config) { c.MaxStdoutBytes = 4096 })
	res, _ := runner.Run(context.Background(), b, req())
	if res.ErrorCode != runner.CodeOutputTooLarge {
		t.Fatalf("%+v", res)
	}
}

func TestTimeoutKillsGrandchild(t *testing.T) {
	pidfile := t.TempDir() + "/pid"
	b, _ := newB(t, `sleep 300 & echo $! > '`+pidfile+`'; sleep 300`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	c := b.Generate(ctx, req())
	if c.Status != runner.StatusUnknown {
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

func TestPromptModeOmitsSchema(t *testing.T) {
	b, f := newB(t, echo(okStream), func(c *codex.Config) { c.SchemaMode = runner.SchemaModePrompt })
	res, _ := runner.Run(context.Background(), b, req())
	if res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
	for _, a := range f.Argv(t) {
		if a == "--output-schema" {
			t.Fatal("prompt mode must not pass --output-schema")
		}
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
