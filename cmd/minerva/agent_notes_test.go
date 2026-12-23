package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func noteClient(t *testing.T, e *evEnv) *mcp.ClientSession {
	t.Helper()
	return namedNoteClient(t, e, "")
}

func namedNoteClient(t *testing.T, e *evEnv, name string) *mcp.ClientSession {
	t.Helper()
	return testNoteClient(t, mcpOwner{data: e.data, timeout: 3 * time.Second, agent: name}, "")
}

func testNoteClient(t *testing.T, owner mcpOwner, space string) *mcp.ClientSession {
	t.Helper()
	srv := newMCPServer(owner, space)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "notes-fixture", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestTaskEditsInheritHomeContext(t *testing.T) {
	f := newTaskFixture(t)
	project := f.project("Home")
	var receipt model.BeliefReceipt
	task := f.task(project, "create")
	task.TagIDs = &[]string{f.tag(project, "release").ID}
	f.call("memory_note", task, &receipt)
	edit := model.AgentNoteWrite{SpaceID: "personal", SessionID: "fixture", ID: receipt.Ref.ID, ExpectedRevision: 1,
		Action: "update", RequestID: "move", ContextID: f.project("Other")}
	if got := f.call("memory_note", edit, nil); !strings.Contains(got, "conflict") {
		t.Fatal(got)
	}
	edit.ContextID = ""
	for _, action := range []string{"update", "complete", "reopen", "cancel", "reopen", "retire"} {
		edit.Action, edit.ExpectedRevision = action, receipt.Ref.Revision
		edit.RequestID = fmt.Sprintf("%s-%d", action, edit.ExpectedRevision)
		if action != "update" {
			edit.Reason, edit.TransitionSource = "Owner decision", exactTaskSource(f.citation)
		}
		f.call("memory_note", edit, &receipt)
		v, err := f.svc.OpenMemory(t.Context(), model.Auth{Principal: "owner", Owner: true}, receipt.Ref)
		if err != nil || v.Belief == nil || !slices.Equal(v.Belief.HomeContexts, []string{project}) || receipt.Ref.Revision != edit.ExpectedRevision+1 {
			t.Fatalf("%s: %+v, %v", action, receipt, err)
		}
	}
}

func TestAgentContextOverviewAcrossSessions(t *testing.T) {
	e := newEvEnv(t)
	tmp := filepath.Join(e.dir, "rollout.jsonl")
	if err := os.WriteFile(tmp, []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"codex-a\",\"cwd\":\"/shared\"}}\n{\"type\":\"response_item\",\"id\":\"one\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"nuthatch\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][]string{{"claude", "../../testdata/demo"}, {"codex", tmp}} {
		if _, _, err := e.run("import", "--provider", v[0], "--path", v[1], "--origin", "fixture", "--space", "personal", "--progress", "never"); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ := startTestOwner(t, e, nil, nil)
	client := noteClient(t, e)
	call := func(name string, in, out any) {
		t.Helper()
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: in})
		if err != nil || result.IsError != (out == nil) {
			t.Fatal(name, result, err)
		}
		if out != nil {
			if err = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var label model.OwnerContext
	call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "Birds"}, &label)
	host, err := ownerclient.Open(t.Context(), e.data)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	match, err := host.FindOwnerContexts(t.Context(), model.ContextLookup{SpaceID: "personal", Name: "Birds"})
	if err != nil || match.Exact == nil || match.Exact.ID != label.ID {
		t.Fatal(match, err)
	}
	var citation model.NoteCitation
	var conv string
	for _, term := range []string{"зимородок", "nuthatch", "keep"} {
		var page model.SearchPage
		call("source_search", map[string]string{"space_id": "personal", "text": term}, &page)
		if len(page.Results) == 0 {
			t.Fatal(term, page)
		}
		h := page.Results[0]
		if term == "зимородок" {
			var around model.SourcePage
			call("source_around", model.SourceAroundRequest{Ref: h.Ref}, &around)
			part := around.Items[0].Parts[0]
			citation = model.NoteCitation{Span: part.Ref, Quote: part.Text}
			conv = h.ConversationID
		}
		if term == "nuthatch" {
			mark, err := host.WriteOwnerMark(t.Context(), model.MarkWrite{SpaceID: "personal", ContextID: label.ID, Action: "attach", Evidence: &h.Ref, SessionID: "harness"})
			if err != nil || mark.Author != "agent/harness" || mark.Scope != "conversation" {
				t.Fatal(mark, err)
			}
			page, err := host.ContextOverview(t.Context(), model.ContextOverviewRequest{SpaceID: "personal", ConversationID: h.ConversationID, TimeZone: "Europe/Moscow"})
			if err != nil || len(page.Contexts) != 1 || page.Contexts[0].Context.ID != label.ID {
				t.Fatal(page, err)
			}
		}
		var mark model.OwnerMark
		call("context_mark", model.MarkWrite{SpaceID: "personal", ContextID: label.ID, Action: "attach", Evidence: &h.Ref, OwnConversationID: h.ConversationID, SessionID: "one"}, &mark)
	}
	day := "2000-02-29"
	task := model.AgentNoteWrite{SpaceID: "personal", ContextID: label.ID, Action: "create", SessionID: "one", RequestID: "task", RecordKind: "commitment", Statement: "Book a visit", Assignee: "owner", Due: &day, Citations: []model.NoteCitation{citation}, TransitionSource: exactTaskSource(citation)}
	var receipt, replay, decision model.BeliefReceipt
	call("memory_note", task, &receipt)
	call("memory_note", task, &replay)
	if !replay.Replayed || replay.Ref != receipt.Ref {
		t.Fatal(replay)
	}
	record := task
	record.TransitionSource = nil
	record.RecordKind, record.Assignee, record.Due, record.RequestID, record.Statement = "decision", "", nil, "decision", "Take the train"
	call("memory_note", record, &decision)
	client = noteClient(t, e)
	for _, v := range [][]string{{"claude", "fixture", "demo-session"}, {"codex", "fixture", "codex-a"}, {"chatgpt", "web", "conv-ev"}} {
		var page model.ContextOverview
		call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", Provider: v[0], Origin: v[1], SessionID: v[2]}, &page)
		if len(page.Contexts) != 1 {
			t.Fatal(v, page)
		}
		c := page.Contexts[0]
		if len(c.OverdueTasks) != 1 || len(c.OpenTasks) != 0 || c.OverdueTasks[0].Ref != receipt.Ref || c.OverdueTasks[0].Source != citation.Span || len(c.Decisions) != 1 || c.Decisions[0].Ref != decision.Ref {
			t.Fatal(c)
		}
	}
	var hook bytes.Buffer
	if err := runCompactHook(strings.NewReader(`{"hook_event_name":"SessionStart","source":"startup","session_id":"demo-session"}`), &hook, "personal", "fixture", e.data); err != nil || !strings.Contains(hook.String(), decision.Ref.ID) {
		t.Fatal(hook.String(), err)
	}
	var unknown model.ContextOverview
	call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", Provider: "codex", Origin: "fixture", SessionID: "other-thread", Directory: "/shared"}, &unknown)
	if unknown.Status != "not_imported" || len(unknown.Contexts) != 0 || len(unknown.Candidates) != 1 || unknown.Candidates[0] != "Birds" {
		t.Fatal(unknown)
	}
	for _, tt := range []struct{ source, cwd, want string }{
		{"startup", "/unknown", ""}, {"startup", "/shared", "Birds"}, {"compact", "/unknown", "Retry context_overview"},
	} {
		hook.Reset()
		event, _ := json.Marshal(map[string]string{"hook_event_name": "SessionStart", "source": tt.source, "session_id": "unimported", "cwd": tt.cwd})
		if err := runCompactHook(bytes.NewReader(event), &hook, "personal", "fixture", e.data); err != nil || (tt.want == "" && hook.Len() != 0) || !strings.Contains(hook.String(), tt.want) || (tt.source == "startup" && strings.Contains(hook.String(), "Retry")) {
			t.Fatal(tt, hook.String(), err)
		}
	}
	task.Action, task.ID, task.RequestID, task.ExpectedRevision, task.SessionID = "complete", receipt.Ref.ID, "close", 1, "two"
	task.Assignee, task.Due, task.Statement, task.RecordKind = "", nil, "", ""
	call("memory_note", task, nil)
	task.Reason = "Owner confirmed the visit"
	var closed model.BeliefReceipt
	call("memory_note", task, &closed)
	if closed.Status != model.StatusCompleted || closed.Ref.Revision != 2 {
		t.Fatal(closed)
	}
	call("memory_note", task, &replay)
	if !replay.Replayed {
		t.Fatal(replay)
	}
	h, err := svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, receipt.Ref.ID)
	if err != nil || len(h) != 2 || h[1].Note.Assignee != "owner" || h[1].Note.Due != day || h[1].ValidUntil != nil || h[1].Author != "agent/two" || h[1].Reason != task.Reason {
		t.Fatal(h, err)
	}
	task.RequestID = "stale"
	call("memory_note", task, nil)
	var latest model.ContextOverview
	call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", ConversationID: conv}, &latest)
	if len(latest.Contexts) != 1 || len(latest.Contexts[0].OverdueTasks) != 0 {
		t.Fatal(latest)
	}
	// Quoting a user does not make the user responsible for a self-assigned plan.
	self := record
	self.TransitionSource = exactTaskSource(citation)
	self.RequestID, self.RecordKind, self.Assignee = "self", "plan", "agent"
	var own model.BeliefReceipt
	call("memory_note", self, &own)
	self.Action, self.RequestID, self.ID, self.ExpectedRevision, self.Reason = "cancel", "cancel", own.Ref.ID, 1, "Work withdrawn"
	call("memory_note", self, &closed)
	h, err = svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, own.Ref.ID)
	if err != nil || len(h) != 2 || closed.Status != model.StatusArchived || h[1].Attribution != model.AttributionUser || h[1].Note.Assignee != "agent" {
		t.Fatal(closed, h, err)
	}
	var renamed model.OwnerContext
	call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "Nature"}, &renamed)
	call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "merge", ID: label.ID, TargetID: renamed.ID}, &renamed)
	call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", Name: "Birds"}, &latest)
	if len(latest.Contexts) != 1 || latest.Contexts[0].Context.ID != renamed.ID || latest.Contexts[0].Decisions[0].Ref != decision.Ref {
		t.Fatal(latest)
	}
	source, err := svc.OpenSource(t.Context(), model.Auth{Principal: "owner", Owner: true}, model.SourceRef{EventID: citation.Span.EventID, Revision: citation.Span.Revision})
	if err != nil {
		t.Fatal(err)
	}
	record.RequestID = "wrong-quote"
	record.Citations = []model.NoteCitation{{Span: citation.Span, Quote: strings.Repeat("z", len(citation.Quote))}}
	call("memory_note", record, nil)
	if _, err = svc.DeleteArtifact(t.Context(), model.Auth{Principal: "owner", Owner: true}, source.ArtifactID); err != nil {
		t.Fatal(err)
	}
	call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", Name: "Nature"}, &latest)
	if len(latest.Contexts) != 1 || len(latest.Contexts[0].Decisions) != 0 {
		t.Fatal(latest)
	}

}
