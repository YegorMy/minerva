package minerva_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/adapters/codex"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/model"
)

func TestAgentImportVisibleP2Path(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			stamp := time.Now().UTC().Format(time.RFC3339Nano)
			rows := []map[string]any{}
			if provider == "claude" {
				rows = append(rows, map[string]any{"type": "user", "uuid": "u", "sessionId": "synthetic", "timestamp": stamp,
					"message": map[string]any{"role": "user", "content": "<system-reminder>synthetic runtime</system-reminder>\nsynthetic owner é"}})
			} else {
				rows = append(rows, map[string]any{"type": "session_meta", "timestamp": stamp, "payload": map[string]any{"id": "synthetic"}},
					map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "u", "type": "message", "role": "user",
						"content": []map[string]any{{"type": "input_text", "text": "<environment_context>synthetic runtime</environment_context>\nsynthetic owner é"}}}})
			}
			if provider == "claude" {
				rows = append(rows,
					map[string]any{"type": "assistant", "uuid": "a", "parentUuid": "u", "sessionId": "synthetic", "timestamp": stamp, "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "thinking", "thinking": "synthetic hidden"}, {"type": "text", "text": "synthetic assistant"}}}},
					map[string]any{"type": "user", "uuid": "m", "parentUuid": "a", "sessionId": "synthetic", "timestamp": stamp, "isMeta": true, "message": map[string]any{"role": "user", "content": "synthetic meta"}},
					map[string]any{"type": "user", "uuid": "t", "parentUuid": "m", "sessionId": "synthetic", "timestamp": stamp, "message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "c", "content": "synthetic tool"}}}})
			} else {
				rows = append(rows,
					map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "a", "type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "synthetic assistant"}}}},
					map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "m", "type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "# AGENTS.md synthetic"}}}},
					map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "analysis", "type": "message", "role": "assistant", "channel": "analysis", "content": []map[string]any{{"type": "output_text", "text": "synthetic hidden"}}}},
					map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "t", "type": "function_call_output", "call_id": "c", "output": "synthetic tool"}},
					map[string]any{"type": "event_msg", "timestamp": stamp, "payload": map[string]any{"type": "agent_message", "message": "synthetic assistant"}})
			}
			pathEvents := len(rows)
			if provider == "claude" {
				pathEvents = 2 // session projection retains only events with visible parts
				rows = append(rows, map[string]any{"type": "user", "uuid": "side", "parentUuid": "t", "sessionId": "synthetic", "isSidechain": true, "timestamp": stamp, "message": map[string]any{"role": "user", "content": "synthetic sidechain"}})
			}
			var data []byte
			rawByID := map[string]string{}
			for _, row := range rows {
				b, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				data = append(data, append(b, '\n')...)
				id, _ := row["uuid"].(string)
				if provider == "codex" {
					id, _ = row["payload"].(map[string]any)["id"].(string)
				}
				rawByID[provider+":event:"+id] = string(b)
			}
			input := filepath.Join(root, "input")
			if err := os.MkdirAll(filepath.Join(input, "subagents"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(input, "synthetic.jsonl"), data, 0600); err != nil {
				t.Fatal(err)
			}
			childRows := []map[string]any{}
			childKey := provider + ":session:child"
			if provider == "claude" {
				childKey += "/agent:worker.jsonl"
				childRows = append(childRows, map[string]any{"type": "user", "uuid": "child-u", "sessionId": "child", "timestamp": stamp, "isSidechain": true, "message": map[string]any{"role": "user", "content": "synthetic child"}})
			} else {
				childRows = append(childRows, map[string]any{"type": "session_meta", "timestamp": stamp, "payload": map[string]any{"id": "child", "parent_thread_id": "synthetic", "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": "synthetic"}}}}}, map[string]any{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "child-u", "type": "message", "role": "user", "content": "synthetic child"}})
			}
			var childData []byte
			for _, row := range childRows {
				b, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				childData = append(childData, append(b, '\n')...)
			}
			if err := os.WriteFile(filepath.Join(input, "subagents", "worker.jsonl"), childData, 0600); err != nil {
				t.Fatal(err)
			}
			blobs, err := blobfs.New(filepath.Join(root, "data", "blobs"))
			if err != nil {
				t.Fatal(err)
			}
			repo, err := sqlite.Open(ctx, filepath.Join(root, "data"), blobs)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := minerva.New(repo, repo, blobs, claude.New(), codex.New())
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			receipt, err := svc.ImportPath(ctx, owner, provider, "synthetic", "sp", input)
			if err != nil || receipt.Status != "completed" {
				t.Fatalf("import: %+v %v", receipt, err)
			}
			convKey := provider + ":session:synthetic"
			cid := app.ConversationID("sp", provider, "synthetic", convKey)
			m, status, err := repo.ReadManifest(ctx, owner, "sp", cid)
			if err != nil || status != model.ReadOK {
				t.Fatalf("P2 path: %s %v", status, err)
			}
			if len(m.Parts) != 2 {
				t.Fatalf("visible parts=%d, want owner and assistant", len(m.Parts))
			}
			if len(m.Path) != pathEvents {
				t.Fatalf("active path omitted events: got %d want %d", len(m.Path), pathEvents)
			}
			if m.ProjectionVersion != "visible-parts/2" {
				t.Fatal("unversioned visibility change")
			}
			if receipt.TextCoverage == nil || receipt.TextCoverage.Visible.Bytes != int64(len("\nsynthetic owner é")+len("synthetic assistant")) || receipt.TextCoverage.Excluded["subagent"].Bytes == 0 {
				t.Fatalf("message coverage: %+v", receipt.TextCoverage)
			}
			child, childStatus, err := repo.ReadManifest(ctx, owner, "sp", app.ConversationID("sp", provider, "synthetic", childKey))
			if err != nil || childStatus != model.ReadOK || len(child.Parts) != 0 {
				t.Fatalf("child entered P2: %s %d %v", childStatus, len(child.Parts), err)
			}
			part := m.Parts[0]
			e, err := svc.OpenSource(ctx, owner, model.SourceRef{EventID: part.EventID, Revision: part.Revision})
			if err != nil {
				t.Fatal(err)
			}
			if e.Parts[part.PartIndex].Text != "\nsynthetic owner é" {
				t.Fatalf("visible text was lost or runtime leaked: %+v", e.Parts)
			}
			if e.OccurredAt == nil || e.OccurredAt.Format(time.RFC3339Nano) != stamp {
				t.Fatal("source timestamp changed")
			}
			if string(e.Raw) != rawByID[e.ExternalID] {
				t.Fatal("raw record changed")
			}
			again, err := svc.ImportPath(ctx, owner, provider, "synthetic", "sp", input)
			if err != nil || again.Created != 0 || again.Revised != 0 {
				t.Fatalf("replay changed source: %+v %v", again, err)
			}
		})
	}
}
