package main

import (
	"encoding/json"
	"errors"
	"io"

	"aluna/minerva/internal/adapters/claude"
	"aluna/minerva/internal/app"
	"aluna/minerva/model"
)

func runCompactHook(in io.Reader, out io.Writer, space, origin string) error {
	var event struct {
		Name      string `json:"hook_event_name"`
		Source    string `json:"source"`
		SessionID string `json:"session_id"`
	}
	data, err := io.ReadAll(io.LimitReader(in, maxMemoryFile+1))
	if err != nil || len(data) > maxMemoryFile || json.Unmarshal(data, &event) != nil {
		return errors.New("invalid Claude hook input")
	}
	if event.Name != "SessionStart" || event.Source != "compact" {
		return nil
	}
	if event.SessionID == "" {
		return errors.New("missing Claude session ID")
	}
	conversation := app.ConversationID(space, "claude", origin, claude.SessionKey(event.SessionID))
	request, err := json.Marshal(model.MemoryStatusRequest{SpaceID: space, ConversationID: conversation})
	if err != nil {
		return err
	}
	return encode(out, map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName":     "SessionStart",
		"additionalContext": "To recover earlier messages, call mcp__minerva__memory_status with " + string(request) + ".",
	}})
}
