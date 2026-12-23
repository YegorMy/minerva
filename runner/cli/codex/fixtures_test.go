package codex_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// Fixtures are scrubbed real stdout captures of codex 0.164.0 (synthetic smoke input only).
func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "testdata", "cli", name))
	if err != nil {
		t.Fatal(err)
	}
	return "cat '" + p + "'"
}

func TestRealCapturePlainOK(t *testing.T) {
	b, _ := newB(t, fixture(t, "codex-plain_json.stdout"), nil)
	r := req()
	r.Schema = []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
	res, _ := runner.Run(context.Background(), b, r)
	if res.Status != runner.StatusOK || string(res.Payload) != `{"answer":"ok"}` {
		t.Fatalf("%+v", res)
	}
	u := res.Usage
	if *u.InputTokens != 16893 || *u.OutputTokens != 15 || *u.CacheReadTokens != 0 || *u.CacheWriteTokens != 0 || *u.ReasoningTokens != 0 {
		t.Fatalf("%+v", u)
	}
}

func TestRealCaptureCommandExecutionIsToolCall(t *testing.T) {
	b, _ := newB(t, fixture(t, "codex-tool.stdout"), nil)
	res, _ := runner.Run(context.Background(), b, req())
	if res.ErrorCode != runner.CodeToolCall {
		t.Fatalf("%+v", res)
	}
}
