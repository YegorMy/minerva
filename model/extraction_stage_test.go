package model

// P2.2a model-level vectors (see internal/storage/sqlite/stage_fx_test.go for the full ID -> test table).
//   E04  TestE04TimeBindingIdentityUnchanged, TestE04RenderWireBytes
//   E05  TestE05RenderWireIsTheAuthoritativeEncoder (together with extraction/segment golden tests)

import (
	"reflect"
	"strings"
	"testing"
)

// The persisted TimeBinding keeps its fields and digest under time-binding/1 (the reviewer's
// correction: no Scope field is added; Scope() is only a helper).
func TestE04TimeBindingIdentityUnchanged(t *testing.T) {
	b := TimeBinding{Version: TimeBindingVersion, Provider: "chatgpt", Origin: "owner-export", ScopeKind: "corpus", ScopeID: "corpus-1", Zone: "Europe/Moscow"}
	if got := b.SHA256(); got != "5d0872cac78ffdc362b36696af47870051af40466ae6055aa7e53a6efb8dac59" {
		t.Fatalf("time-binding/1 digest moved: %s", got)
	}
	if n := reflect.TypeOf(b).NumField(); n != 6 {
		t.Fatalf("TimeBinding has %d fields, want the original 6", n)
	}
	if got := b.Scope(); got != (TimeBindingScope{Kind: "corpus", ID: "corpus-1"}) {
		t.Fatalf("scope helper: %+v", got)
	}
}

func TestE04RenderWireBytes(t *testing.T) {
	sp, tm := "Alice", "2026-03-02T10:15:00Z"
	got, err := RenderWire(WireConversation{ConversationID: "c", ContextID: "c", Events: []WireEvent{
		{EventID: "e1#1/0", Role: "user", Speaker: &sp, Time: &tm, Text: "a<b>&\u2028\"\n"},
		{EventID: "e2#1/0@0-3", Role: "assistant", Text: "世é"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"conversation_id":"c","context_id":"c","events":[{"event_id":"e1#1/0","role":"user","speaker":"Alice","time":"2026-03-02T10:15:00Z","text":"a<b>&\u2028\"\n"},{"event_id":"e2#1/0@0-3","role":"assistant","speaker":null,"time":null,"text":"世é"}]}`
	if string(got) != want {
		t.Fatalf("wire bytes\n got %s\nwant %s", got, want)
	}
	empty, err := RenderWire(WireConversation{ConversationID: "c", ContextID: "c"})
	if err != nil || string(empty) != `{"conversation_id":"c","context_id":"c","events":[]}` || strings.HasSuffix(string(empty), "\n") {
		t.Fatalf("empty wire %q %v", empty, err)
	}
}

func TestE05RenderWireIsTheAuthoritativeEncoder(t *testing.T) {
	if a := WireAlias("e", 2, 1, false, 0, 0); a != "e#2/1" {
		t.Fatal(a)
	}
	if a := WireAlias("e", 2, 1, true, 5, 9); a != "e#2/1@5-9" {
		t.Fatal(a)
	}
}
