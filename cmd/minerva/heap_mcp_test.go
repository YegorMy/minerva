package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPHeapBeforeFirstPublication(t *testing.T) {
	e := newEvEnv(t)
	svc, _ := startTestOwner(t, e, nil, nil)
	ctx := t.Context()
	page, err := svc.SearchSources(ctx, model.Auth{Principal: "local-owner", Owner: true}, model.SearchQuery{SpaceID: "personal", Text: "зимородок"})
	if err != nil || len(page.Results) != 1 {
		t.Fatal(page, err)
	}
	cs := testNoteClient(t, mcpOwner{data: e.data, timeout: 3 * time.Second}, "personal")
	for _, tc := range []struct {
		name string
		args any
	}{
		{"heap_node_list", map[string]int{"level": 4}},
		{"heap_node_open", map[string]int{"level": 4, "node": 0}},
		{"heap_path", map[string]any{"source": page.Results[0].Ref}},
	} {
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !r.IsError || len(r.Content) != 1 {
			t.Fatal(tc.name, r, err)
		}
		got := r.Content[0].(*mcp.TextContent).Text
		if got != "not_found: no heap generation has been published for this space" {
			t.Fatal(tc.name, got)
		}
	}
}

func TestMCPHeapRoundTripAcrossGenerations(t *testing.T) {
	e := newEvEnv(t)
	ctx := t.Context()
	auth := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	var hidden atomic.Pointer[string]
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if id := hidden.Load(); id != nil && r.Auth.Principal == "agent:aluna" && r.Operation == policy.SourceRead && r.ObjectID == *id {
			return model.ErrDenied
		}
		return nil
	})
	svc, _ := startTestOwner(t, e, nil, nil, minerva.WithPolicyGate(gate))
	client := testNoteClient(t, mcpOwner{agent: "aluna", data: e.data, timeout: 3 * time.Second}, "personal")
	call := func(name string, args, out any) string {
		t.Helper()
		r, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || r.IsError != (out == nil) || len(r.Content) != 1 {
			t.Fatal(name, r, err)
		}
		if out == nil {
			return r.Content[0].(*mcp.TextContent).Text
		}
		b, err := json.Marshal(r.StructuredContent)
		if err != nil || json.Unmarshal(b, out) != nil {
			t.Fatal(name, string(b), err)
		}
		return ""
	}
	find := func(term string) model.Hit {
		t.Helper()
		page, err := svc.SearchSources(ctx, auth, model.SearchQuery{SpaceID: "personal", Text: term})
		if err != nil || len(page.Results) != 1 {
			t.Fatal(term, page, err)
		}
		return page.Results[0]
	}
	importChat := func(dir, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "conversations.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ImportPath(ctx, auth, "chatgpt", "web", "personal", dir); err != nil {
			t.Fatal(err)
		}
	}
	first, second := find("зимородок"), find("погоду")
	duplicate := strings.NewReplacer("conv-ev", "conv-duplicate", "зимородок", "чайка", "погоду", "ветер").Replace(evConv)
	importChat(t.TempDir(), duplicate)
	if other := find("чайка"); other.Title != first.Title || other.ConversationID == first.ConversationID {
		t.Fatal(other, first)
	}
	publishMCPHeapFixture(t, e.data, "heap-first", []model.Hit{first, second})
	var listing model.HeapPage
	call("heap_node_list", map[string]int{"level": 1, "limit": 1}, &listing)
	if listing.Generation != "heap-first" || len(listing.Nodes) != 1 || listing.Next == nil {
		t.Fatal(listing)
	}
	if got := call("heap_node_open", map[string]int{"level": 1, "node": 999}, nil); got != "not_found" {
		t.Fatal(got)
	}
	openSource := func(ref model.SourceRef) model.SourceMessage {
		t.Helper()
		var page model.SourcePage
		call("source_around", model.SourceAroundRequest{Ref: ref}, &page)
		for _, item := range page.Items {
			if item.Ref == ref {
				return item
			}
		}
		t.Fatal("anchor missing", page)
		return model.SourceMessage{}
	}
	for node, hit := range []model.Hit{first, second} {
		var topic model.HeapPage
		call("heap_node_open", map[string]int{"level": 1, "node": node}, &topic)
		if len(topic.Examples) != 1 || topic.Examples[0].Ref != hit.Ref || topic.Examples[0].ConversationID != first.ConversationID {
			t.Fatal(topic)
		}
		msg := openSource(topic.Examples[0].Ref)
		if msg.ConversationID != first.ConversationID || msg.Parts[0].Text != topic.Examples[0].Parts[0].Text {
			t.Fatal(msg, topic)
		}
	}
	pathArgs := func(ref model.SourceRef) any { return map[string]any{"source": ref} }
	var oldPath model.HeapPath
	call("heap_path", pathArgs(first.Ref), &oldPath)
	if oldPath.Generation != "heap-first" || oldPath.Status != "assigned" || len(oldPath.Nodes) != 4 || oldPath.Nodes[0].Node != 0 {
		t.Fatal(oldPath)
	}
	hidden.Store(&first.Ref.EventID)
	var restricted model.HeapPage
	call("heap_node_open", map[string]int{"level": 1, "node": 0}, &restricted)
	if restricted.Node == nil || restricted.Node.PreviewRef != nil || len(restricted.Examples) != 0 {
		t.Fatal(restricted)
	}
	if got := call("heap_path", pathArgs(first.Ref), nil); !strings.Contains(got, "denied") || strings.Contains(got, first.Ref.EventID) {
		t.Fatal(got)
	}
	hidden.Store(nil)

	// A new message and a title change leave the earlier message references intact.
	updated := strings.NewReplacer(`"title":"t"`, `"title":"renamed"`, `"current_node":"n2"`, `"current_node":"n3"`).Replace(evConv)
	updated = strings.TrimSuffix(updated, "}}]") + `,"n3":{"id":"n3","message":{"id":"m3","author":{"role":"user"},"create_time":12,"content":{"content_type":"text","parts":["ещё сообщение об утках"]}},"parent":"n2","children":[]}}}]`
	dir := filepath.Join(e.dir, "export")
	importChat(dir, updated)
	late := find("утках")
	if found := find("зимородок"); found.Ref != first.Ref || found.Title != "renamed" || found.ConversationID != first.ConversationID {
		t.Fatal(found, first)
	}
	if msg := openSource(late.Ref); msg.ConversationID != first.ConversationID || msg.Parts[0].Text != "ещё сообщение об утках" {
		t.Fatal(msg)
	}
	var outside model.HeapPath
	call("heap_path", pathArgs(late.Ref), &outside)
	if outside.Status != "outside_snapshot" || outside.Generation != "heap-first" || len(outside.Nodes) != 0 {
		t.Fatal(outside)
	}

	publishMCPHeapFixture(t, e.data, "heap-next", []model.Hit{second, first, late})
	var path model.HeapPath
	call("heap_path", pathArgs(first.Ref), &path)
	if path.Status != "assigned" || path.Generation != "heap-next" || len(path.Nodes) != 4 || path.Nodes[0].Node != 1 || openSource(first.Ref).ConversationID != first.ConversationID {
		t.Fatal(path)
	}
	if got := call("heap_node_list", map[string]any{"level": 1, "cursor": listing.Next}, nil); !strings.Contains(got, "conflict") {
		t.Fatal(got)
	}
	importChat(dir, strings.Replace(updated, "вопрос про зимородок", "уточнение про зимородок", 1))
	if got := call("heap_path", pathArgs(first.Ref), nil); !strings.Contains(got, "conflict") {
		t.Fatal(got)
	}
	if msg := openSource(first.Ref); msg.Parts[0].Text != "вопрос про зимородок на реке" || msg.ConversationID != first.ConversationID {
		t.Fatal(msg)
	}
}

// Seed completed generations with fixed memberships, without running an index or heap build.
func publishMCPHeapFixture(t *testing.T, data, gen string, members []model.Hit) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "minerva.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO heap_generations(id,space_id,input_vector,projection,embedding,algorithm,corpus_wm,control_wm,expected_active,state)
		VALUES (?,'personal','fixture','fixture','fixture','fixture',0,0,'','draft')`, gen)
	exec(`INSERT INTO heap_nodes(generation,level,node,parent_level,parent) VALUES (?,4,0,NULL,NULL),(?,3,0,4,0),(?,2,0,3,0)`, gen, gen, gen)
	for i, hit := range members {
		exec(`INSERT INTO heap_nodes(generation,level,node,parent_level,parent) VALUES (?,1,?,2,0)`, gen, i)
		exec(`INSERT INTO heap_members(generation,event_id,revision,conversation_id,ordinal,position,leaf,how) VALUES (?,?,?,?,?,?,?,'vector')`,
			gen, hit.Ref.EventID, hit.Ref.Revision, hit.ConversationID, i+1, i+1, i)
	}
	exec(`UPDATE heap_generations SET state='staged' WHERE id=?`, gen)
	exec(`UPDATE heap_generations SET state='published' WHERE id=?`, gen)
	exec(`INSERT INTO heap_active(space_id,generation) VALUES ('personal',?) ON CONFLICT(space_id) DO UPDATE SET generation=excluded.generation`, gen)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
