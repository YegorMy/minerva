package main

import (
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPContextMarkValidation(t *testing.T) {
	client := noteClient(t, newEvEnv(t))
	for _, tc := range []struct {
		action   string
		evidence any
		want     []string
	}{
		{"add", nil, []string{"action", "attach", "remove"}},
		{"private-action", nil, []string{"action", "attach", "remove"}},
		{"attach", nil, []string{"evidence.event_id", "evidence.revision"}},
		{"attach", map[string]any{"event_id": "private-event", "revision": 0}, []string{"evidence.revision", "positive"}},
		{"attach", map[string]any{"event_id": "private-event", "revision": "private-text"}, []string{"evidence.revision"}},
		{"remove", nil, []string{"mark_id", "expected_revision"}},
	} {
		args := map[string]any{"space_id": "personal", "session_id": "private-session", "context_id": "private-context", "own_conversation_id": "private-conversation", "action": tc.action}
		if tc.evidence != nil {
			args["evidence"] = tc.evidence
		}
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "context_mark", Arguments: args})
		if err != nil || !result.IsError || len(result.Content) != 1 {
			t.Fatal(tc.action, result, err)
		}
		message := result.Content[0].(*mcp.TextContent).Text
		for _, field := range tc.want {
			if !strings.Contains(message, field) {
				t.Errorf("%s: expected %q in %q", tc.action, field, message)
			}
		}
		if strings.Contains(message, "private-") {
			t.Errorf("%s: error exposed an argument value: %s", tc.action, message)
		}
	}
}

func TestMCPReadToolsThroughOwner(t *testing.T) {
	e := newEvEnv(t)
	ctx := t.Context()
	srv := newMCPServer(mcpOwner{data: e.data, timeout: 5 * time.Second}, "personal")
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	session, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if got := cs.InitializeResult().Instructions; !strings.Contains(got, memoryInstructions) || !strings.Contains(got, `default to "personal"`) {
		t.Fatalf("initialize instructions: %q", got)
	}
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for _, tool := range list.Tools {
		if tool.Annotations.ReadOnlyHint != (tool.Name != "tag_edit" && tool.Name != "area_move" && tool.Name != "card_write" && tool.Name != "context_edit" && tool.Name != "context_mark" && tool.Name != "conversation_tag_edit" && tool.Name != "memory_note" && tool.Name != "project_note_write" && tool.Name != "task_tag_edit" && tool.Name != "task_transition_source_correct") {
			t.Fatal(tool.Name)
		}
		schema := tool.InputSchema.(map[string]any)
		props := schema["properties"].(map[string]any)
		if tool.Name == "context_overview" && props["limit"].(map[string]any)["maximum"] != float64(50) {
			t.Fatalf("context_overview limit schema: %v", props["limit"])
		}
		if tool.Name == "memory_note" {
			if props["transition_source"] == nil || props["decision"] != nil || props["owner_event_id"] != nil {
				t.Fatalf("memory_note schema exposed the decision address: %v", props)
			}
		}
		if tool.Name == "context_mark" {
			actions, _ := props["action"].(map[string]any)["enum"].([]any)
			if !slices.Equal(actions, []any{"attach", "remove"}) {
				t.Fatalf("context_mark action enum: %v", actions)
			}
		}
		field, hasSpace := props["space_id"].(map[string]any)
		if hasSpace != (tool.Name != "source_around") || hasSpace && field["default"] != "personal" {
			t.Fatalf("bad space default on %s", tool.Name)
		}
		tools = append(tools, tool.Name)
	}
	slices.Sort(tools)
	if !slices.Equal(tools, []string{"area_move", "area_tree", "card_read", "card_write", "context_edit", "context_find", "context_mark", "context_marks", "context_overview", "conversation_tag_edit", "conversation_tag_list", "conversation_task_history", "heap_node_list", "heap_node_open", "heap_path", "memory_memo", "memory_note", "memory_status", "project_note_read", "project_note_write", "search", "source_around", "source_search", "source_timeline", "tag_edit", "tag_find", "task_history", "task_list", "task_tag_edit", "task_tag_list", "task_transition_source_correct"}) {
		t.Fatal(tools)
	}
	call := func(name string, args any, out any) {
		t.Helper()
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(name, err)
		}
		if r.IsError != (out == nil) || len(r.Content) != 1 {
			t.Fatalf("%s: %+v", name, r)
		}
		if out == nil {
			return
		}
		if err := json.Unmarshal([]byte(r.Content[0].(*mcp.TextContent).Text), out); err != nil {
			t.Fatal(err)
		}
	}
	args := map[string]any{"query": "зимородок"}
	call("search", args, nil) // Discovery works without the owner, reads require it.
	invalid, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "context_overview", Arguments: map[string]any{"name": "Лето", "limit": 60}})
	if err != nil || !invalid.IsError || !strings.Contains(invalid.Content[0].(*mcp.TextContent).Text, "50") {
		t.Fatalf("MCP context_overview limit 60: %v, %v", invalid, err)
	}
	embCfg := e.config(localCfg(embedServer(t, new(atomic.Int64)).URL))
	cfg, _ := localReranker(t, e)
	emb, err := loadLoopbackEmbedder(embCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.run("evidence", "build", "--space", "personal", "--embedding-config", embCfg, "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	opts, err := serveOptions(commandOptions{rerankConfig: cfg, embeddingConfig: embCfg}, emb)
	if err != nil {
		t.Fatal(err)
	}
	startTestOwner(t, e, nil, nil, opts...)
	var label model.OwnerContext
	call("context_edit", map[string]string{"action": "create", "name": "Лето"}, &label)
	var found model.ContextMatches
	call("context_find", model.ContextLookup{SpaceID: "personal", Name: "ЛЕТО"}, &found)
	if label.ID == "" || found.Exact == nil || found.Exact.ID != label.ID {
		t.Fatal(label, found)
	}
	readOnly := mcpOwner{data: e.data, timeout: 5 * time.Second}
	// Call the owner directly so the MCP schema cannot mask a missing owner detail.
	if _, err := readOnly.call(ctx, "context.overview", model.ContextOverviewRequest{SpaceID: "personal", Name: "Лето", Limit: 60}); err == nil || !strings.HasPrefix(err.Error(), "invalid: limit") || !strings.Contains(err.Error(), "50") {
		t.Fatalf("context.overview limit 60: %v", err)
	}
	if _, err := readOnly.call(ctx, "context.edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "Другое"}); err == nil || err.Error() != "invalid" {
		t.Fatalf("mutation on read transport: %v", err)
	}
	var search searchOutput
	call("search", args, &search)
	if search.Status != "matches" || search.Coverage.Strategy != model.StrategyRerankV1 || len(search.Hits) == 0 || search.Hits[0].Score == nil || len(search.Hits[0].Spans) == 0 || search.Hits[0].Spans[0].Text == "" {
		t.Fatal(search)
	}
	call("search", map[string]any{"space_id": "personal", "query": "зимородок", "strategy": "dense-v1"}, nil)
	var literals model.SearchPage
	call("source_search", map[string]any{"space_id": "personal", "text": "зимородок", "tier": "short"}, &literals)
	if len(literals.Results) != 1 {
		t.Fatal(literals)
	}
	var other model.SearchPage
	call("source_search", map[string]any{"space_id": "another", "text": "зимородок"}, &other)
	if len(other.Results) != 0 {
		t.Fatal("explicit space did not override default")
	}
	hit := literals.Results[0]
	dated := search.Hits[0].Spans[0]
	if dated.OccurredAt == nil || dated.SourceTime == nil || dated.OccurredAt.Format(time.RFC3339) != dated.SourceTime.At || dated.SourceTime.Source != "source_record" {
		t.Fatalf("missing source timestamp: %+v", dated)
	}
	day := time.Unix(10, 0).In(time.Local).Format(time.DateOnly)
	call("source_search", map[string]string{"text": "зимородок", "from": day, "until": day}, &literals)
	if len(literals.Results) != 1 {
		t.Fatal(literals)
	}
	var times model.SourcePage
	call("source_timeline", map[string]any{"scope": model.SourceScope{ConversationID: hit.ConversationID}, "from": day, "until": day}, &times)
	if len(times.Items) != 2 {
		t.Fatal(times)
	}
	call("source_search", map[string]string{"text": "зимородок", "until": "2026-02-30"}, nil)
	var around model.SourcePage
	span := search.Hits[0].Spans[0].SpanRef
	span.End = span.Start + 2 // Only the first Cyrillic character of the source.
	call("source_around", map[string]any{"span": span}, &around)
	if len(around.Items) == 0 || len(around.Items[0].Parts) == 0 || len(around.Items[0].Parts[0].Text) <= 2 {
		t.Fatal(around)
	}
	var mark model.OwnerMark
	call("context_mark", map[string]any{"action": "attach", "session_id": "test", "context_id": label.ID, "evidence": model.SourceRef{EventID: span.EventID, Revision: span.Revision}}, &mark)
	var marks model.MarkPage
	call("context_marks", model.MarkLookup{SpaceID: "personal", Evidence: &mark.Evidence}, &marks)
	if len(marks.Marks) != 1 || marks.Marks[0].Scope != "point" || marks.Marks[0].Author != "agent/test" {
		t.Fatal(marks)
	}
	var recent model.SourcePage
	call("source_timeline", map[string]any{"space_id": "personal", "scope": map[string]string{"conversation_id": hit.ConversationID}, "order": "session_back", "limit": 1}, &recent)
	if len(recent.Items) != 1 || recent.Items[0].ConversationID != hit.ConversationID {
		t.Fatal(recent)
	}
	var status model.MemoryStatus
	call("memory_status", model.MemoryStatusRequest{SpaceID: "personal", ConversationID: hit.ConversationID}, &status)
	if status.ConversationID != hit.ConversationID {
		t.Fatal(status)
	}
	call("source_timeline", map[string]string{"space_id": "personal"}, nil)
}
