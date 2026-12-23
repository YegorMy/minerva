package minerva_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/source"
)

func TestChatGPTExportEndToEnd(t *testing.T) {
	dir := t.TempDir()
	export := filepath.Join(dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	conv := `[{"conversation_id":"conv-1","title":"t","current_node":"n3","mapping":{
"root":{"id":"root","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":{"id":"m1","author":{"role":"user"},"create_time":10.5,"content":{"content_type":"text","parts":["вопрос про зимородок"]}},"parent":"root","children":["n2a","n2b"]},
"n2a":{"id":"n2a","message":{"id":"m2a","author":{"role":"assistant"},"create_time":11,"content":{"content_type":"text","parts":["первый вариант"]}},"parent":"n1","children":[]},
"n2b":{"id":"n2b","message":{"id":"m2b","author":{"role":"assistant"},"create_time":12,"content":{"content_type":"text","parts":["второй вариант"]}},"parent":"n1","children":["n3"]},
"n3":{"id":"n3","message":{"id":"m3","author":{"role":"user"},"create_time":13,"content":{"content_type":"text","parts":["спасибо"]}},"parent":"n2b","children":[]}}}]`
	for name, data := range map[string]string{"conversations.json": conv, "chat.html": "<html>", "user.json": "{}"} {
		if err := os.WriteFile(filepath.Join(export, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	s, err := minerva.Open(ctx, filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	r, err := s.ImportPath(ctx, auth, "chatgpt", "chatgpt-web", "personal", export)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "completed" || r.Created < 1 {
		t.Fatalf("first import: %+v", r)
	}
	p, err := s.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: "зимородок", Provider: "chatgpt", Limit: 10})
	if err != nil || len(p.Results) != 1 {
		t.Fatalf("search: %v %+v", err, p)
	}
	for _, token := range []string{"первый", "второй"} {
		p, err = s.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: token, Limit: 10})
		if err != nil || len(p.Results) != 1 {
			t.Fatalf("sibling %s not searchable: %v %+v", token, err, p)
		}
	}
	r2, err := s.ImportPath(ctx, auth, "chatgpt", "chatgpt-web", "personal", export)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Created != 0 || r2.Revised != 0 || r2.Unchanged < 1 {
		t.Fatalf("second import not unchanged: %+v", r2)
	}
}

func TestChatGPTEvidenceLayer(t *testing.T) {
	dir := t.TempDir()
	export := filepath.Join(dir, "export")
	if err := os.Mkdir(export, 0700); err != nil {
		t.Fatal(err)
	}
	msg := func(id, role string, ts int, text string) string {
		b, _ := json.Marshal(text)
		return `{"id":"` + id + `","author":{"role":"` + role + `"},"create_time":` + fmt.Sprint(ts) + `,"content":{"content_type":"text","parts":[` + string(b) + `]}}`
	}
	const quote = "память 😀 зимородка"
	mapping := `"mapping":{
"root":{"id":"root","message":null,"parent":null,"children":["n1"]},
"n1":{"id":"n1","message":` + msg("m1", "user", 10, "вопрос: "+quote+" конец") + `,"parent":"root","children":["n2a","n2b"]},
"n2a":{"id":"n2a","message":` + msg("m2a", "assistant", 11, "вариант А") + `,"parent":"n1","children":[]},
"n2b":{"id":"n2b","message":` + msg("m2b", "assistant", 12, "вариант Б") + `,"parent":"n1","children":["n3"]},
"n3":{"id":"n3","message":` + msg("m3", "user", 13, "спасибо") + `,"parent":"n2b","children":[]}}`
	conv := `[{"conversation_id":"conv-1","title":"t","current_node":"n3",` + mapping + `},` +
		`{"conversation_id":"conv-2","title":"u",` + mapping + `}]`
	if err := os.WriteFile(filepath.Join(export, "conversations.json"), []byte(conv), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := minerva.Open(ctx, filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	snap, cleanup, err := source.Capture(ctx, export, "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	r1, err := s.ImportSnapshot(ctx, auth, "chatgpt", "chatgpt-web", "personal", snap)
	if err != nil || r1.Status != "completed" {
		t.Fatalf("import: %+v %v", r1, err)
	}
	key := func(c, e string) model.LookupKey {
		return model.LookupKey{Provider: "chatgpt", Origin: "chatgpt-web", Space: "personal", ConversationExternalID: c, EventExternalID: e}
	}
	leaf, err := s.LookupCurrent(ctx, auth, key("conv-1", "m3"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.LookupCurrent(ctx, auth, key("conv-1", "m2a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.LookupCurrent(ctx, auth, key("conv-1", "m2b"))
	if err != nil {
		t.Fatal(err)
	}
	// Event 1 gives the conversation id through the public span API.
	m1, err := s.LookupCurrent(ctx, auth, key("conv-1", "m1"))
	if err != nil {
		t.Fatal(err)
	}
	text := "вопрос: " + quote + " конец"
	start := strings.Index(text, quote)
	ref := model.SpanRef{EventID: m1.EventID, Revision: m1.Revision, PartIndex: 0, Start: start, End: start + len(quote)}
	q, err := s.OpenSpan(ctx, auth, ref)
	if err != nil || q.Text != quote {
		t.Fatalf("span: %q %v", q.Text, err)
	}
	// 1. active leaf.
	c1, err := s.OpenConversation(ctx, auth, q.ConversationID)
	if err != nil || c1.ActiveLeafEventID == "" || c1.ActiveLeafEventID != leaf.EventID {
		t.Fatalf("conv-1 leaf: %+v want %s (%v)", c1, leaf.EventID, err)
	}
	if a.EventID == b.EventID || a.EventID == leaf.EventID {
		t.Fatal("siblings collapsed")
	}
	// 2. no current_node.
	m1b, err := s.LookupCurrent(ctx, auth, key("conv-2", "m1"))
	if err != nil {
		t.Fatal(err)
	}
	q2, err := s.OpenSpan(ctx, auth, model.SpanRef{EventID: m1b.EventID, Revision: m1b.Revision, Start: 0, End: 2})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.OpenConversation(ctx, auth, q2.ConversationID)
	if err != nil || c2.ActiveLeafEventID != "" {
		t.Fatalf("conv-2 leaf: %+v %v", c2, err)
	}
	// 4. occurrence lookup by artifact digest and stored locator.
	if len(snap.Files) != 1 {
		t.Fatalf("files: %+v", snap.Files)
	}
	occ, err := s.LookupOccurrence(ctx, auth, model.OccurrenceSelector{ArtifactSHA256: snap.Files[0].SHA256, Locator: "conversations.json#conv-1/n1"})
	if err != nil || occ.EventID != m1.EventID || occ.Revision != m1.Revision {
		t.Fatalf("occurrence: %+v want %+v (%v)", occ, m1, err)
	}
	// 5. conversation context.
	cx, err := s.ContextForConversation(ctx, auth, q.ConversationID)
	if err != nil || cx.Kind != model.ContextConversation {
		t.Fatalf("context: %+v %v", cx, err)
	}
	// 3. identical re-import: unchanged, leaf unchanged.
	r2, err := s.ImportSnapshot(ctx, auth, "chatgpt", "chatgpt-web", "personal", snap)
	if err != nil || r2.Created != 0 || r2.Revised != 0 || r2.Unchanged < 1 {
		t.Fatalf("re-import: %+v %v", r2, err)
	}
	c1b, err := s.OpenConversation(ctx, auth, q.ConversationID)
	if err != nil || c1b.ActiveLeafEventID != leaf.EventID {
		t.Fatalf("leaf after re-import: %+v %v", c1b, err)
	}
	leaf2, _ := s.LookupCurrent(ctx, auth, key("conv-1", "m3"))
	if leaf2 != leaf {
		t.Fatalf("leaf event changed: %+v vs %+v", leaf2, leaf)
	}
}
