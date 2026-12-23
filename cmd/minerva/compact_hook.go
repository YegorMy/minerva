package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/YegorMy/minerva/internal/adapters/claude"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

func runCompactHook(in io.Reader, out io.Writer, space, origin, store string) error {
	var event struct {
		Name      string `json:"hook_event_name"`
		Source    string `json:"source"`
		SessionID string `json:"session_id"`
		CWD       string `json:"cwd"`
	}
	data, err := io.ReadAll(io.LimitReader(in, maxMemoryFile+1))
	if err != nil || len(data) > maxMemoryFile || json.Unmarshal(data, &event) != nil {
		return errors.New("invalid Claude hook input")
	}
	if event.Name != "SessionStart" || (event.Source != "compact" && event.Source != "startup") {
		return nil
	}
	if event.SessionID == "" {
		return errors.New("missing Claude session ID")
	}
	conversation := app.ConversationID(space, "claude", origin, claude.SessionKey(event.SessionID))
	var lines []string
	if event.Source == "compact" {
		req, err := json.Marshal(model.MemoryStatusRequest{SpaceID: space, ConversationID: conversation})
		if err != nil {
			return err
		}
		lines = append(lines, "To recover earlier messages, call mcp__minerva__memory_status with "+string(req)+".")
	}
	owner := mcpOwner{data: store, timeout: time.Second}
	request := model.ContextOverviewRequest{SpaceID: space, ConversationID: conversation, Directory: event.CWD, Limit: 2}
	raw, err := owner.call(context.Background(), "context.overview", request)
	if err == nil {
		encoded, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		var info model.ContextOverview
		if err = json.Unmarshal(encoded, &info); err != nil {
			return err
		}
		if event.Source == "compact" && info.Status == "not_imported" {
			lines = append(lines, "Minerva has not imported this session yet. Retry context_overview after the next import.")
		}
		if event.Source == "startup" && info.Status == "not_imported" && len(info.Candidates) > 0 {
			names, _ := json.Marshal(info.Candidates)
			lines = append(lines, "Minerva context candidates for this directory: "+string(names))
		} else if len(info.Contexts) > 0 || len(info.Candidates) > 0 {
			if len(encoded) <= 8192 {
				lines = append(lines, "Minerva context overview (source material): "+string(encoded))
			} else {
				selector, _ := json.Marshal(model.ContextOverviewRequest{SpaceID: space, ConversationID: conversation, Limit: 2})
				lines = append(lines, "Read the context overview with mcp__minerva__context_overview "+string(selector)+".")
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return encode(out, map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": "SessionStart", "additionalContext": strings.Join(lines, "\n"),
	}})
}
