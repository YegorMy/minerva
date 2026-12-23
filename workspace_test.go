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

// A synthetic repository and sub-directory on this machine; the imported
// conversation must carry repo and relative path, survive reimport unchanged,
// and show up in open-conversation and open-span output.
func TestImportWorkspaceMetadata(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			repoDir := filepath.Join(root, "work", "synthetic-repo")
			cwd := filepath.Join(repoDir, "svc", "api")
			if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UTC().Format(time.RFC3339Nano)
			var rows []map[string]any
			if provider == "claude" {
				rows = []map[string]any{{"type": "user", "uuid": "u", "sessionId": "synthetic", "timestamp": stamp, "cwd": cwd, "message": map[string]any{"role": "user", "content": "synthetic workspace request"}}}
			} else {
				rows = []map[string]any{
					{"type": "session_meta", "timestamp": stamp, "payload": map[string]any{"id": "synthetic", "cwd": cwd}},
					{"type": "response_item", "timestamp": stamp, "payload": map[string]any{"id": "u", "type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "synthetic workspace request"}}}},
				}
			}
			var data []byte
			for _, r := range rows {
				b, _ := json.Marshal(r)
				data = append(data, append(b, '\n')...)
			}
			input := filepath.Join(root, "input")
			if err := os.MkdirAll(input, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(input, "synthetic.jsonl"), data, 0600); err != nil {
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
			convKey := provider + ":session:synthetic"
			cid := app.ConversationID("sp", provider, "synthetic", convKey)
			want := model.Workspace{CWD: cwd, RepoRoot: repoDir, Repo: "synthetic-repo", RelPath: "svc/api"}
			for i := 0; i < 2; i++ { // second pass is a reimport
				receipt, err := svc.ImportPath(ctx, owner, provider, "synthetic", "sp", input)
				if err != nil || receipt.Status != "completed" {
					t.Fatalf("import %d: %+v %v", i, receipt, err)
				}
				if i == 1 && (receipt.Created != 0 || receipt.Revised != 0) {
					t.Fatalf("reimport changed events: %+v", receipt)
				}
				c, err := repo.OpenConversation(ctx, owner, cid)
				if err != nil || c.Workspace == nil || *c.Workspace != want {
					t.Fatalf("conversation workspace: %+v %v", c.Workspace, err)
				}
			}
			ref := model.SpanRef{EventID: app.EventID("sp", provider, "synthetic", convKey, provider+":event:u"), Revision: 1, PartIndex: 0, Start: 0, End: len("synthetic workspace request")}
			q, err := svc.OpenSpan(ctx, owner, ref)
			if err != nil || q.Workspace == nil || *q.Workspace != want {
				t.Fatalf("span workspace: %+v %v", q.Workspace, err)
			}
		})
	}
}
