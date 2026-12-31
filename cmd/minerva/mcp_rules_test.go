package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Go through the MCP client and the owner socket: both transports must retain the rule.
func TestMCPInvalidArgumentRules(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	const space = "personal"
	cases := []struct {
		name  string
		in    any
		field string
	}{
		{"project_note_read", model.ProjectNoteLookup{SpaceID: space, ID: "example", Drafts: true}, "omit drafts"},
		{"project_note_read", model.ProjectNoteLookup{SpaceID: space, Limit: 20}, "context_find"},
		{"project_note_read", model.ProjectNoteLookup{SpaceID: space, ContextID: "example", Drafts: true, Retired: true}, "drafts"},
		{"project_note_read", model.ProjectNoteLookup{SpaceID: space, ContextID: "example", Revision: 1}, "revision requires"},
		{"project_note_read", model.ProjectNoteLookup{SpaceID: space, ContextID: "example", Limit: 201}, "200"},
		{"project_note_write", model.ProjectNoteWrite{SpaceID: space, ContextID: "example", SessionID: "s", RequestID: "r", Action: "publish", Topic: "topic", Title: "title", Body: "body"}, "64 citations"},
		{"project_note_write", model.ProjectNoteWrite{SpaceID: space, ContextID: "example", SessionID: "s", RequestID: "r", Action: "draft", Title: "title"}, "topic"},
		{"project_note_write", model.ProjectNoteWrite{SpaceID: space, ContextID: "example", SessionID: "s", RequestID: "r", Action: "edit", ID: "example", ExpectedRevision: 1, Body: "body", Edits: []model.ProjectNoteEdit{{Old: "a", New: "b"}}}, "body"},
		{"card_read", model.CardLookup{SpaceID: space, ID: "example", Revision: -1}, "revision"},
		{"card_write", model.CardWrite{SpaceID: space, SessionID: "s", RequestID: "r", Action: "merge", ID: "x", ExpectedRevision: 1}, "target_id"},
		{"search", mcpSemanticQuery{SpaceID: space, Query: " "}, "query"},
		{"source_search", sourceSearchParams{SearchQuery: model.SearchQuery{SpaceID: space, Text: "hi", Order: "recent"}}, "oldest"},
		{"source_timeline", model.SourceTimelineRequest{SpaceID: space}, "scope"},
		{"source_around", model.SourceAroundRequest{}, "ref"},
		{"memory_status", model.MemoryStatusRequest{SpaceID: space}, "conversation_id"},
		{"memory_memo", map[string]string{"space_id": space, "context_name": strings.Repeat("a", 257)}, "256"},
		{"memory_note", model.AgentNoteWrite{SpaceID: space, SessionID: "s", RequestID: "r", Action: "update"}, "expected_revision"},
		{"task_tag_edit", model.TaskTagWrite{SpaceID: space, SessionID: "s", ContextID: "c", Action: "rename", Name: "tag"}, "id"},
		{"task_tag_list", model.TaskTagLookup{SpaceID: space}, "context_id"},
		{"task_history", model.TaskHistoryRequest{SpaceID: space, TaskID: "test", Before: -1}, "before"},
		{"task_list", model.TaskListRequest{SpaceID: space, Limit: 201}, "200"},
		{"task_transition_source_correct", model.TaskSourceCorrectionRequest{SpaceID: space, SessionID: "s"}, "expected_source_version"},
		{"context_overview", model.ContextOverviewRequest{SpaceID: space, ContextID: "c", Name: "n", TagID: "tag", Provider: "claude"}, "session_id"},
		{"context_find", model.ContextLookup{SpaceID: space, ID: "c", Name: "n"}, "name"},
		{"context_find", model.ContextLookup{SpaceID: space, Cursor: "page", AfterID: "area"}, "without selectors or after_id"},
		{"tag_edit", model.TagEdit{SpaceID: space, SessionID: "s", Kind: "area", ID: "x", Tag: "rust", Op: "invalid", RequestID: "r", Source: &model.TaskSourceChoice{Kind: "self"}}, "op must"},
		{"tag_find", model.TagFind{SpaceID: space}, "exactly one"},
		{"area_move", model.AreaMove{SpaceID: space, SessionID: "s", ID: "note", Kind: "note", ToAreaID: "area", RequestID: "move", ExpectedPlacementVersion: new(int64(-1)), Source: &model.TaskSourceChoice{Kind: "self"}}, "expected_placement_version"},
		{"area_tree", model.AreaTreeRequest{SpaceID: space}, "area_id"},
		{"area_tree", model.AreaTreeRequest{SpaceID: space, AreaID: "area", View: "all"}, "neighbors or items"},
		{"area_tree", model.AreaTreeRequest{SpaceID: space, AreaID: "area", Limit: 51}, "50"},
		{"context_edit", model.ContextWrite{SpaceID: space, Action: "rename"}, "name"},
		{"context_marks", model.MarkLookup{SpaceID: space}, "selector"},
		{"context_mark", model.MarkWrite{SpaceID: space, SessionID: "s", Action: "remove"}, "mark_id"},
		{"conversation_tag_edit", map[string]any{"space_id": space, "context_id": "c", "tag_id": "t", "session_id": "s", "action": "rename", "conversation_id": "example"}, "assign"},
		{"conversation_tag_list", model.TaggedConversationRequest{SpaceID: space, ContextID: "c"}, "tag_id"},
		{"conversation_task_history", map[string]any{"space_id": space, "conversation_id": "example", "relation": "other"}, "based_on"},
		{"heap_node_list", model.HeapBrowseRequest{SpaceID: space, Level: 6}, "level"},
		{"heap_node_open", model.HeapBrowseRequest{SpaceID: space, Level: 2}, "node"},
		{"heap_path", model.HeapPathRequest{SpaceID: space}, "revision"},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen[tc.name] = true
			res, err := f.client.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.in})
			if err != nil || !res.IsError || len(res.Content) != 1 {
				t.Fatalf("%s: %+v, %v", tc.name, res, err)
			}
			got := res.Content[0].(*mcp.TextContent).Text
			if !(strings.HasPrefix(got, "invalid: ") || strings.HasPrefix(got, "invalid input: ")) || !strings.Contains(got, tc.field) {
				t.Errorf("want field rule containing %q, got %q", tc.field, got)
			}
		})
	}
	list, err := f.client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if !seen[tool.Name] {
			t.Error("missing bad-argument case for", tool.Name)
		}
	}
}

func TestMCPToolErrorFromOlderOwner(t *testing.T) {
	for _, bare := range []error{errors.New("invalid"), model.ErrInvalid} {
		if got := mcpToolError("card_read", bare); !strings.Contains(got.Error(), "card_read") {
			t.Fatal(got)
		}
	}
	for _, specific := range []error{nil, model.ErrProjectNoteQuote, model.ErrDenied, errors.New("conflict")} {
		if got := mcpToolError("card_read", specific); got != specific {
			t.Fatal(got)
		}
	}
}
