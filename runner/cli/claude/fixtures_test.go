package claude_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/cli/claude"
)

// Fixtures are scrubbed real stdout captures of claude 2.1.319 (synthetic smoke input only).
func fixtureScript(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "testdata", "cli", name))
	if err != nil {
		t.Fatal(err)
	}
	return "cat '" + p + "'"
}

const (
	plainSchema = `{"type":"object","properties":{"answer":{"type":"string","enum":["ok"]}},"required":["answer"],"additionalProperties":false}`
	arithSchema = `{"type":"object","properties":{"result":{"type":"integer"}},"required":["result"],"additionalProperties":false}`
	textSchema  = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
)

func runFixture(t *testing.T, fixture, schema string) runner.Result {
	t.Helper()
	b, _ := newB(t, fixtureScript(t, fixture), nil)
	r := req()
	r.Schema = []byte(schema)
	res, err := runner.Run(context.Background(), b, r)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRealCaptureNativeOK(t *testing.T) {
	cases := []struct {
		fixture, schema, payload     string
		input, cacheRead, cacheWrite int64
		output                       int64
	}{
		{"claude-plain_json.stdout", plainSchema, `{"answer":"ok"}`, 1165, 800, 363, 53},
		{"claude-arithmetic.stdout", arithSchema, `{"result":42}`, 1163, 798, 363, 51},
	}
	for _, c := range cases {
		res := runFixture(t, c.fixture, c.schema)
		if res.Status != runner.StatusOK || string(res.Payload) != c.payload {
			t.Fatalf("%s: %+v", c.fixture, res)
		}
		u := res.Usage
		if *u.InputTokens != c.input || *u.CacheReadTokens != c.cacheRead || *u.CacheWriteTokens != c.cacheWrite ||
			*u.OutputTokens != c.output || *u.ReasoningTokens != 0 {
			t.Fatalf("%s: %+v", c.fixture, u)
		}
		if res.Backend.ActualModel != "claude-haiku-5-5" {
			t.Fatalf("%+v", res.Backend)
		}
	}
}

func TestRealCaptureNestedOK(t *testing.T) {
	schema := `{"type":"object","properties":{"title":{"type":"string","minLength":1,"maxLength":120},` +
		`"entities":{"type":"array","minItems":1,"maxItems":8,"items":{"type":"object","properties":{"name":{"type":"string","minLength":1},"kind":{"type":"string","enum":["person","place","thing"]},"mentions":{"type":"integer"}},"required":["name","kind","mentions"],"additionalProperties":false}},` +
		`"confidence":{"type":"number"},"complete":{"type":"boolean"}},"required":["title","entities","confidence","complete"],"additionalProperties":false}`
	res := runFixture(t, "claude-nested_schema.stdout", schema)
	if res.Status != runner.StatusOK || *res.Usage.InputTokens != 1392 || *res.Usage.OutputTokens != 421 {
		t.Fatalf("%+v", res)
	}
	var v struct{ Entities []any }
	if json.Unmarshal(res.Payload, &v) != nil || len(v.Entities) != 4 {
		t.Fatalf("%s", res.Payload)
	}
}

func TestRealCaptureToolProvokeIsOKRefusalText(t *testing.T) {
	res := runFixture(t, "claude-tool.stdout", textSchema)
	if res.Status != runner.StatusOK {
		t.Fatalf("%+v", res)
	}
}

func TestToolUseStopRequiresAllConditions(t *testing.T) {
	// Start from the real capture and break one condition at a time.
	mutations := map[string]string{
		`"permission_denials":[]`:       `"permission_denials":[{"tool_name":"Bash"}]`,
		`"terminal_reason":"completed"`: `"terminal_reason":"aborted"`,
		`"num_turns":2`:                 `"num_turns":3`,
		`"spawned":0`:                   `"spawned":1`,
		`"safety_stops":0`:              `"safety_stops":1`,
		`"web_search_requests":0`:       `"web_search_requests":2`,
		`"web_fetch_requests":0`:        `"web_fetch_requests":1`,
		`"structured_output":{`:         `"structured_output_x":{`,
	}
	for from, to := range mutations {
		script := fixtureScript(t, "claude-plain_json.stdout") + " | sed 's/" + escapeSed(from) + "/" + escapeSed(to) + "/'"
		b, _ := newB(t, script, nil)
		r := req()
		r.Schema = []byte(plainSchema)
		res, _ := runner.Run(context.Background(), b, r)
		if res.Status == runner.StatusOK {
			t.Fatalf("accepted with %s -> %s", from, to)
		}
	}
}

func escapeSed(s string) string {
	out := ""
	for _, c := range s {
		if c == '/' || c == '&' || c == '\\' || c == '[' || c == ']' || c == '.' || c == '*' || c == '^' || c == '$' {
			out += `\`
		}
		out += string(c)
	}
	return out
}

func TestPromptModeRejectsToolUseStop(t *testing.T) {
	b, _ := newB(t, fixtureScript(t, "claude-plain_json.stdout"), func(c *claude.Config) { c.SchemaMode = runner.SchemaModePrompt })
	r := req()
	r.Schema = []byte(plainSchema)
	if res, _ := runner.Run(context.Background(), b, r); res.Status == runner.StatusOK {
		t.Fatalf("%+v", res)
	}
}
