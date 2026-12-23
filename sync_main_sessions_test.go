package minerva_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestMainSessionsUsesClaudePhysicalPathAndCodexHeader(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			s := open(t, t.TempDir())
			write := func(rel, body string) string {
				t.Helper()
				p := filepath.Join(root, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				return p
			}
			mainHeader := "{\"type\":\"session_meta\",\"payload\":{\"id\":\"main\"}}\n"
			var child string
			var incomplete string
			if provider == "claude" {
				write("main.jsonl", message("m", "", "user", "main")+"\n")
				child = write("s/subagents/worker.jsonl", message("w", "", "user", "worker")+"\n")
				write("agent-one.jsonl", message("w2", "", "user", "worker2")+"\n")
			} else {
				write("main.jsonl", "\n"+mainHeader)
				child = write("unremarkable.jsonl", "{\"type\":\"session_meta\",\"payload\":{\"id\":\"child\",\"source\":{\"subagent\":{\"thread_spawn\":{}}}}}\n")
				write("other.jsonl", "{\"type\":\"session_meta\",\"payload\":{\"id\":\"other\",\"parent_thread_id\":\"main\"}}\n")
				incomplete = write("still-being-created.jsonl", "{\"type\":\"session_meta\",\"payload\":{\"id\":\"pending\"}}")
			}
			opts := model.SyncOptions{Mode: model.SyncPoll, MainSessionsOnly: true}
			sync := func(path string) model.ImportReceipt {
				t.Helper()
				r, err := s.SyncOnceWithOptions(context.Background(), owner, provider, "mac", "s", path, opts)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			if r := sync(child); r.Files.ExcludedSubagents != 1 || r.Files.Verified != 0 || r.Created != 0 {
				t.Fatalf("explicit subagent %+v", r)
			}
			r := sync(root)
			if r.Created != 1 || r.Files.ExcludedSubagents != 2 || r.Files.Imported != 1 {
				t.Fatalf("main selection %+v", r)
			}
			if incomplete != "" {
				if r.Files.Unclassified != 1 {
					t.Fatalf("missing header %+v", r)
				}
				f, err := os.OpenFile(incomplete, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteString("\n"); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
				if r = sync(root); r.Created != 1 || r.Files.Unclassified != 0 || r.Files.Skipped != 1 {
					t.Fatalf("completed header %+v", r)
				}
			}
			opts.MainSessionsOnly = false
			if r := sync(root); r.Files.ExcludedSubagents != 0 || r.Files.Imported != 2 {
				t.Fatalf("later all-file import %+v", r)
			}
		})
	}
}

func TestMainSessionsChecksFrozenCodexHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	write := func(header string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(fmt.Sprintf("%-110s\n", header)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("{\"type\":\"session_meta\",\"payload\":{\"id\":\"main\"}}")
	replaced := false
	ctx := source.WithProgress(context.Background(), func(p source.Progress) {
		if !replaced && p.Phase == source.Capturing {
			replaced = true
			// Both valid records occupy the same number of bytes.
			write("{\"type\":\"session_meta\",\"payload\":{\"parent_thread_id\":\"m\"}}")
		}
	})
	s := open(t, t.TempDir())
	r, err := s.SyncOnceWithOptions(ctx, owner, "codex", "mac", "s", path, model.SyncOptions{MainSessionsOnly: true})
	if err != nil || !replaced || r.Created != 0 || r.Files.ExcludedSubagents != 1 {
		t.Fatalf("changed header %+v %v", r, err)
	}
}
