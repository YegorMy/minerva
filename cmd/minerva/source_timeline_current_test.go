package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func TestMCPSourceTimelineCurrentConversation(t *testing.T) {
	f := newTaskFixture(t)
	standalone := f.client
	turnFile := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	writeTurnFixture(t, turnFile, strings.Replace(ownerTurnFixture, "e000131", "e000002", 1))
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, timeout: 3 * time.Second, turnFile: turnFile}, "personal")
	init := f.client.InitializeResult().Instructions
	if strings.Contains(init, "memory_status") || strings.Contains(init, "After context compaction") ||
		!strings.Contains(init, "source_timeline with current_conversation=true and order=session_back") {
		t.Fatal(init)
	}
	if got := standalone.InitializeResult().Instructions; !strings.Contains(got, "After context compaction, call memory_status") {
		t.Fatal(got)
	}

	journal := filepath.Join(t.TempDir(), turnConversation+".jsonl")
	rows := fmt.Sprintf(`{"conversation_id":"%[1]s","event_id":"e000001","role":"system","kind":"conversation_start","time":"2026-11-22T10:15:00Z","data":{"format":"aluna-journal/1"}}
{"conversation_id":"%[1]s","event_id":"e000002","turn_id":"t0007","role":"owner","kind":"message","time":"2026-11-22T10:15:01Z","text":"Track kingfisher sightings"}
`, turnConversation)
	if err := os.WriteFile(journal, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	owner := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if _, err := f.svc.SyncOnce(t.Context(), owner, "aluna", "mac", "personal", journal); err != nil {
		t.Fatal(err)
	}
	var found model.SearchPage
	f.call("source_search", map[string]string{"text": "kingfisher"}, &found)
	if len(found.Results) != 1 {
		t.Fatal(found)
	}
	conversation := found.Results[0].ConversationID

	// No scope and no space_id: the default space and the turn file select the Aluna journal.
	var current, explicit model.SourcePage
	f.call("source_timeline", map[string]any{"current_conversation": true, "order": "session_back"}, &current)
	f.call("source_timeline", map[string]any{"scope": model.SourceScope{ConversationID: conversation}, "order": "session_back"}, &explicit)
	if len(current.Items) == 0 || current.Items[0].ConversationID != conversation || current.Items[0].Parts[0].Text != "Track kingfisher sightings" || !reflect.DeepEqual(current, explicit) {
		t.Fatal(current, explicit)
	}
	got := f.call("source_timeline", map[string]any{"current_conversation": true, "scope": model.SourceScope{ConversationID: conversation}}, nil)
	if !strings.Contains(got, "choose either current_conversation=true or a scope anchor") {
		t.Fatal(got)
	}
	f.client = standalone
	if got := f.call("source_timeline", map[string]any{"space_id": "personal", "current_conversation": true}, nil); !strings.Contains(got, "turn_unavailable") {
		t.Fatal(got)
	}
}
