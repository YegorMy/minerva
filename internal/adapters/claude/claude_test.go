package claude

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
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
func TestQueuedHumanPromptIsVisible(t *testing.T) {
	root := t.TempDir()
	data := `{"type":"user","uuid":"u1","sessionId":"s1","message":{"role":"user","content":"hello"}}` + "\n" +
		`{"type":"attachment","uuid":"q1","parentUuid":"u1","sessionId":"s1","attachment":{"type":"queued_command","origin":{"kind":"human"},"humanTurn":true,"prompt":"also check the logs"}}` + "\n" +
		`{"type":"attachment","uuid":"n1","parentUuid":"u1","sessionId":"s1","attachment":{"type":"queued_command","origin":{"kind":"task-notification"},"prompt":"done"}}` + "\n" +
		`{"type":"attachment","uuid":"p1","parentUuid":"u1","sessionId":"s1","attachment":{"type":"queued_command","origin":{"kind":"peer"},"prompt":"ping"}}` + "\n" +
		`{"type":"queue-operation","uuid":"o1","parentUuid":"u1","sessionId":"s1","operation":"enqueue","content":"also check the logs"}` + "\n"
	if e := os.WriteFile(filepath.Join(root, "q.jsonl"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	s := source.Snapshot{Root: root, Fingerprint: "fp", Files: []source.File{{Path: "q.jsonl"}}}
	st, e := New().Open(context.Background(), s, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	events := map[string]*source.Event{}
	for {
		r, e := st.Next(context.Background())
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if r.Event != nil {
			events[r.Event.Key] = r.Event
		}
	}
	q := events["claude:event:q1"]
	if q == nil || q.Role != "user" || q.Kind != "user" || !model.VisibleEvent(q.Role, q.Kind) {
		t.Fatalf("human queued prompt not visible: %#v", q)
	}
	if len(q.Parts) != 1 || q.Parts[0].Kind != "text" || q.Parts[0].Text != "also check the logs" {
		t.Fatalf("human queued prompt parts: %#v", q.Parts)
	}
	for _, key := range []string{"claude:event:n1", "claude:event:p1", "claude:event:o1"} {
		ev := events[key]
		if ev == nil || model.VisibleEvent(ev.Role, ev.Kind) {
			t.Fatalf("%s must stay opaque, got %#v", key, ev)
		}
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
