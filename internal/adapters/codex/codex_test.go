package codex

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/source"
)

func TestRolloutEvents(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sessions", "2026")
	if e := os.MkdirAll(p, 0700); e != nil {
		t.Fatal(e)
	}
	data := `{"type":"session_meta","payload":{"id":"s1","cwd":"/repo","forked_from_id":"parent"}}` + "\n" + `{"type":"response_item","payload":{"id":"r1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"},{"type":"future_block","text":"secret"}]}}` + "\n" + `{"type":"response_item","payload":{"id":"tool","type":"function_call","call_id":"c","name":"run","arguments":"{\"x\":1}"}}` + "\n" + `{"type":"response_item","payload":{"id":"out","type":"function_call_output","call_id":"c","output":"done"}}` + "\n" + `{"type":"event_msg","payload":{"type":"agent_message","message":"answer"}}` + "\n" + `{"type":"turn_context","payload":{}}` + "\n" + `{"type":"new_future","payload":{}}`
	if e := os.WriteFile(filepath.Join(p, "rollout.jsonl"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	s := source.Snapshot{Root: root, Fingerprint: "x", Files: []source.File{{Path: "sessions/2026/rollout.jsonl"}}}
	m, e := New().Inspect(context.Background(), s)
	if e != nil || m.Files != 1 || len(m.Warnings) < 2 {
		t.Fatalf("manifest %#v %v", m, e)
	}
	st, e := New().Open(context.Background(), s, source.Checkpoint{})
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	var conv, events int
	seen := map[string]bool{}
	var parent string
	for {
		r, e := st.Next(context.Background())
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if r.Conversation != nil {
			if !seen[r.Conversation.Key] {
				conv++
				seen[r.Conversation.Key] = true
			}
			parent = r.Conversation.ParentKey
		}
		if r.Event != nil {
			events++
			if r.Event.Key == "codex:event:r1" && (len(r.Event.Parts) != 2 || r.Event.Parts[0].Text != "answer" || string(r.Event.Parts[1].Raw) != `{"type":"future_block","text":"secret"}`) {
				t.Fatalf("content parts: %#v", r.Event.Parts)
			}
			if r.Event.Key == "codex:event:tool" && r.Event.Parts[0].Kind != "tool_use" {
				t.Fatalf("tool: %#v", r.Event.Parts)
			}
			if r.Event.Kind == "event_msg" && (len(r.Event.Parts) != 1 || r.Event.Parts[0].Kind != "opaque") {
				t.Fatal("mirrored prose was indexed")
			}
			if r.Event.Raw == nil {
				t.Fatal("raw missing")
			}
		}
	}
	if conv != 1 || events != 7 || parent != "codex:session:parent" {
		t.Fatalf("conv=%d events=%d", conv, events)
	}
}
