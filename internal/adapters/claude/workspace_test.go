package claude

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestCompactSummaryAndWorkspace(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "work", "repo")
	sub := filepath.Join(repo, "pkg", "x")
	if e := os.MkdirAll(filepath.Join(repo, ".git"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.MkdirAll(sub, 0700); e != nil {
		t.Fatal(e)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	rows := []map[string]any{
		{"type": "summary", "sessionId": "s"},
		{"type": "user", "uuid": "u1", "sessionId": "s", "timestamp": stamp, "cwd": sub, "message": map[string]any{"role": "user", "content": "synthetic request"}},
		{"type": "user", "uuid": "u2", "parentUuid": "u1", "sessionId": "s", "timestamp": stamp, "cwd": filepath.Join(root, "elsewhere"), "isCompactSummary": true, "message": map[string]any{"role": "user", "content": "synthetic compaction summary"}},
	}
	var data []byte
	for _, r := range rows {
		b, _ := json.Marshal(r)
		data = append(data, append(b, '\n')...)
	}
	if e := os.WriteFile(filepath.Join(root, "s.jsonl"), data, 0600); e != nil {
		t.Fatal(e)
	}
	st, e := New().Open(context.Background(), source.Snapshot{Root: root, Files: []source.File{{Path: "s.jsonl"}}}, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	kinds := map[string]string{}
	var ws *model.Workspace
	for {
		r, e := st.Next(context.Background())
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if r.Conversation != nil && r.Conversation.Workspace != nil {
			ws = r.Conversation.Workspace
		}
		if r.Event != nil {
			kinds[r.Event.Key] = r.Event.Parts[0].Kind
		}
	}
	if kinds["claude:event:u1"] != "text" || kinds["claude:event:u2"] != "compact_summary_text" {
		t.Fatalf("part kinds: %v", kinds)
	}
	want := model.Workspace{CWD: sub, RepoRoot: repo, Repo: "repo", RelPath: "pkg/x", CWDChanged: true}
	if ws == nil || *ws != want {
		t.Fatalf("workspace: %+v want %+v", ws, want)
	}
}
