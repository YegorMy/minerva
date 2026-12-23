package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestCompactPointerMatchesImportedSession(t *testing.T) {
	e := newEvEnv(t)
	if _, _, err := e.run("import", "--provider", "claude", "--path", "../../testdata/demo", "--origin", "fixture", "--space", "test", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	payload := `{"hook_event_name":"SessionStart","source":"compact","session_id":"demo-session","transcript_path":"/unread/private"}`
	if err := runCompactHook(strings.NewReader(payload), &out, "test", "fixture", e.data); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Hook struct {
			Name string `json:"hookEventName"`
			Line string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	line := result.Hook.Line
	if result.Hook.Name != "SessionStart" || strings.Count(line, "mcp__minerva__memory_status") != 1 || strings.ContainsAny(line, "\n\r") || strings.Contains(line, "unread") {
		t.Fatal(result)
	}
	_, args, ok := strings.Cut(line, " with ")
	var statusReq model.MemoryStatusRequest
	if !ok || json.Unmarshal([]byte(strings.TrimSuffix(args, ".")), &statusReq) != nil {
		t.Fatal(line)
	}
	raw, _, err := e.run("memory", "status", "--request", toolRequest(t, e.dir, statusReq))
	var got struct {
		Result model.MemoryStatus `json:"result"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &got) != nil || got.Result.Leaf == nil || got.Result.ConversationID != statusReq.ConversationID {
		t.Fatal(raw, err)
	}
	for _, input := range []string{strings.Replace(payload, "compact", "startup", 1), strings.Replace(payload, "compact", "resume", 1), strings.Replace(payload, "SessionStart", "PostCompact", 1)} {
		out.Reset()
		if err := runCompactHook(strings.NewReader(input), &out, "test", "fixture", e.data); err != nil || out.Len() != 0 {
			t.Fatal(out.String(), err)
		}
	}
	out.Reset()
	if err := runCompactHook(strings.NewReader(strings.Replace(payload, "demo-session", "", 1)), &out, "test", "fixture", e.data); err == nil || out.Len() != 0 {
		t.Fatal("missing session accepted")
	}
}
