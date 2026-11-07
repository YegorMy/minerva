package minerva_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva"
	"aluna/minerva/model"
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
