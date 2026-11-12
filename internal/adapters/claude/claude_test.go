package claude

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/source"
)

func TestHistoryAndDiagnostics(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "projects", "p")
	if e := os.MkdirAll(p, 0700); e != nil {
		t.Fatal(e)
	}
	data := `{"type":"user","uuid":"u1","sessionId":"s1","message":{"role":"user","content":"hello"}}` + "\n" + `{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","message":{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"run","input":{"x":1}}]}}` + "\n" + `{"type":"future_event","sessionId":"s1"}` + "\n" + `{"type":` + "\n"
	if e := os.WriteFile(filepath.Join(p, "one.jsonl"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(filepath.Join(p, "two.jsonl"), []byte(`{"type":"user","sessionId":"s2"}`), 0600)
	s := source.Snapshot{Root: root, Fingerprint: "fp", Files: []source.File{{Path: "projects/p/one.jsonl"}, {Path: "projects/p/two.jsonl"}}}
	st, e := New().Open(context.Background(), s, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	convs, events := 0, 0
	seen := map[string]bool{}
	for {
		r, e := st.Next(context.Background())
		if e == io.EOF {
			break
		}
		if e != nil {
			if !strings.Contains(e.Error(), "one.jsonl line 4") {
				t.Fatalf("unsafe/wrong parse error: %v", e)
			}
			break
		}
		if r.Conversation != nil {
			if !seen[r.Conversation.Key] {
				convs++
				seen[r.Conversation.Key] = true
			}
		}
		if r.Event != nil {
			events++
			if r.Event.Key == "claude:event:a1" && r.Event.Parts[0].Kind != "tool_use" {
				t.Fatalf("tool part: %#v", r.Event.Parts)
			}
		}
	}
	if convs != 1 || events != 3 {
		t.Fatalf("conversations=%d events=%d", convs, events)
	}
}
func TestCancellationAndCheckpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "single.jsonl"), []byte(`{"type":"user","sessionId":"s"}`), 0600)
	s := source.Snapshot{Root: root, Files: []source.File{{Path: "single.jsonl"}}}
	st, err := New().Open(context.Background(), s, source.Checkpoint{})
	if err != nil {
		t.Fatal(err)
	}
	if _, e := st.Next(ctx); e == nil {
		t.Fatal("expected cancellation")
	}
	if _, e := New().Open(context.Background(), s, source.Checkpoint{Position: 2}); e == nil {
		t.Fatal("accepted nonzero checkpoint")
	}
}
