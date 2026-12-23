package opencode_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/runner"
)

// Fixtures are scrubbed real stdout captures of opencode 2.2.0 (synthetic smoke input only).
// The final step has no step_finish, so completion is not established: fail closed.
func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "testdata", "cli", name))
	if err != nil {
		t.Fatal(err)
	}
	return "cat '" + p + "'"
}

func TestRealCaptureTextOnlyFailsClosed(t *testing.T) {
	for _, n := range []string{"opencode-plain_json.stdout", "opencode-arithmetic.stdout"} {
		b, _ := newB(t, fixture(t, n), nil)
		res, _ := runner.Run(context.Background(), b, req())
		if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeMalformedResponse {
			t.Fatalf("%s: %+v", n, res)
		}
	}
}

func TestRealCaptureSkillToolIsToolCall(t *testing.T) {
	b, _ := newB(t, fixture(t, "opencode-tool.stdout"), nil)
	res, _ := runner.Run(context.Background(), b, req())
	if res.Status != runner.StatusFailed || res.ErrorCode != runner.CodeToolCall {
		t.Fatalf("%+v", res)
	}
}
