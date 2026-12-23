package claude_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/runner/cli/claude"
)

func TestSolDeltaEndTurnMustRejectReportedActivity(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "cli", "claude-plain_json.stdout"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{runner.SchemaModeNative, runner.SchemaModePrompt} {
		for _, field := range []string{"web_search_requests", "spawned", "safety_stops"} {
			t.Run(string(mode)+"/"+field, func(t *testing.T) {
				var v map[string]any
				if err := json.Unmarshal(raw, &v); err != nil {
					t.Fatal(err)
				}
				v["stop_reason"] = "end_turn"
				switch field {
				case "web_search_requests":
					v["usage"].(map[string]any)["server_tool_use"].(map[string]any)[field] = 1
				case "spawned":
					v["subagent_stats"].(map[string]any)[field] = 1
				case "safety_stops":
					v[field] = 1
				}
				data, _ := json.Marshal(v)
				b, _ := newB(t, echo(string(data)), func(c *claude.Config) { c.SchemaMode = mode })
				r := req()
				r.Schema = []byte(plainSchema)
				res, err := runner.Run(context.Background(), b, r)
				if err != nil {
					t.Fatal(err)
				}
				if res.Status == runner.StatusOK {
					t.Fatalf("%s=1 accepted with end_turn in %s mode", field, mode)
				}
			})
		}
	}
}
