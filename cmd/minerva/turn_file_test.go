package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	turnConversation = "20261122-101500-a1b2"
	ownerTurnFixture = `{"format":"aluna-turn/1","space_id":"personal","origin":"mac","conversation_id":"20261122-101500-a1b2","turn_id":"t0007","started_by":"owner","owner_event_id":"e000131"}`
	wakeTurnFixture  = `{"format":"aluna-turn/1","space_id":"personal","origin":"mac","conversation_id":"20261122-101500-a1b2","turn_id":"t0008","started_by":"harness"}`
)

func writeTurnFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(body+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestMCPTaskTurnCapturedBeforeReplay(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, turnConversation+".turn.json")
	writeTurnFixture(t, path, ownerTurnFixture)
	nextPath := path + ".next"
	writeTurnFixture(t, nextPath, wakeTurnFixture)

	socket, err := ownersocket.Path(data)
	if err != nil {
		t.Fatal(err)
	}
	l, err := listenOwner(socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ready" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req readRequest
		if r.URL.Path != "/write" || decodeReadRequest(r.Body, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		res := readResponse{ID: req.ID}
		switch req.Method {
		case "memory.note.replay":
			// Replace the active turn while the request is waiting for a replay miss.
			if err := os.Rename(nextPath, path); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		case "memory.note":
			res.Result = req.Params
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(res); err != nil {
			t.Error(err)
		}
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	t.Cleanup(func() {
		srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
		os.Remove(socket)
	})

	owner := mcpOwner{data: data, timeout: 3 * time.Second, agent: "aluna", turnFile: path}
	f := taskFixture{t: t, client: testNoteClient(t, owner, "personal")}
	var sent memoryNoteParams
	f.call("memory_note", map[string]any{
		"space_id": "personal", "action": "complete", "request_id": "before-replay", "transition_source": model.TaskSourceChoice{Kind: model.TaskSourceOwnerTurn},
	}, &sent)
	if sent.SessionID != turnConversation || sent.Decision == nil || sent.Decision.TurnID != "t0007" || sent.OwnerEventID != "e000131" {
		t.Fatalf("write used a different turn: %+v, owner event %q", sent.Decision, sent.OwnerEventID)
	}
}

func TestMCPNoteBoundSessionBetweenTurns(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	project := f.project("Bound session")
	legacy := "aluna-" + turnConversation
	task := f.task(project, "old-task")
	task.SessionID = legacy
	var created, edited, pinned, receipt model.BeliefReceipt
	f.call("memory_note", task, &created)
	edit := model.AgentNoteWrite{Action: "update", SpaceID: "personal", ContextID: project, ID: created.Ref.ID,
		ExpectedRevision: 1, RequestID: "old-edit", SessionID: legacy, Due: new("2026-12-01")}
	f.call("memory_note", edit, &edited)
	pin := model.AgentNoteWrite{Action: "create", SpaceID: "personal", RequestID: "old-pin", SessionID: legacy,
		ContextID: project, Pinned: new(true), Statement: "A cited note", Citations: []model.NoteCitation{f.citation}}
	f.call("memory_note", pin, &pinned)

	args := map[string]any{"space_id": "personal", "action": "update", "id": created.Ref.ID, "request_id": "new-edit", "expected_revision": 2, "due": "2026-12-02"}
	if result, err := f.client.CallTool(t.Context(), &mcp.CallToolParams{Name: "memory_note", Arguments: args}); err == nil && !result.IsError {
		t.Fatal("standalone accepted an omitted session_id")
	}

	// The host binding outlives the active turn file. Replaying old spellings must be read-only.
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, timeout: 3 * time.Second, agent: "aluna",
		turnFile: filepath.Join(t.TempDir(), turnConversation+".turn.json")}, "personal")
	for _, old := range []struct {
		in   model.AgentNoteWrite
		want model.BeliefReceipt
	}{{task, created}, {edit, edited}, {pin, pinned}} {
		f.call("memory_note", old.in, &receipt)
		if !receipt.Replayed || receipt.Ref != old.want.Ref || !reflect.DeepEqual(receipt.Transition, old.want.Transition) || !reflect.DeepEqual(receipt.PinUsage, old.want.PinUsage) {
			t.Fatal(old.in.RequestID, receipt)
		}
	}
	edit.Due = new("2026-12-03")
	if got := f.call("memory_note", edit, nil); !strings.Contains(got, "session_mismatch") {
		t.Fatal(got)
	}
	args["session_id"] = legacy
	if got := f.call("memory_note", args, nil); !strings.Contains(got, "session_mismatch") || !strings.Contains(got, "omit session_id") {
		t.Fatal(got)
	}
	delete(args, "session_id")
	f.call("memory_note", args, &edited)
	args["session_id"] = turnConversation
	f.call("memory_note", args, &receipt)
	if edited.Replayed || !receipt.Replayed || receipt.Ref != edited.Ref || edited.Ref.Revision != 3 {
		t.Fatal(edited, receipt)
	}
	history, err := f.svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, created.Ref.ID)
	if err != nil || len(history) != 3 || history[0].Note.SessionID != legacy || history[1].Note.SessionID != legacy || history[2].Note.SessionID != turnConversation {
		t.Fatal(history, err)
	}
}

func TestMCPBoundWriteTools(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	task := f.task(f.project("History"), "task")
	var taskReceipt model.BeliefReceipt
	f.call("memory_note", task, &taskReceipt)
	old := model.CardWrite{Action: "draft", SpaceID: "personal", Kind: "person", Title: "Legacy", SessionID: "aluna-" + turnConversation, RequestID: "legacy-card"}
	var oldCard, replay model.CardReceipt
	f.call("card_write", old, &oldCard)
	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	owner := mcpOwner{data: f.env.data, agent: "aluna", timeout: 3 * time.Second, turnFile: path}
	f.client = testNoteClient(t, owner, "personal")
	f.call("card_write", old, &replay) // A verified historical retry needs no active turn.
	if replay.Outcome != "replayed" || replay.Card != oldCard.Card {
		t.Fatal(replay)
	}
	writeTurnFixture(t, path, ownerTurnFixture)

	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		args["session_id"] = old.SessionID
		if got := f.call(tool, args, nil); !strings.HasPrefix(got, errSessionMismatch.Error()) {
			t.Fatalf("%s: %s", tool, got)
		}
		delete(args, "session_id")
		var first, again map[string]any
		f.call(tool, args, &first)
		args["session_id"] = turnConversation
		f.call(tool, args, &again)
		switch tool {
		case "card_write":
			if first["outcome"] != "created" || again["outcome"] != "replayed" {
				t.Fatal(first, again)
			}
			delete(first, "outcome")
			delete(again, "outcome")
		case "project_note_write":
			if again["replayed"] != true {
				t.Fatal(again)
			}
			delete(again, "replayed")
		}
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("%s: %v, replay %v", tool, first, again)
		}
		return first
	}
	project := call("context_edit", map[string]any{"action": "create", "name": "Bound writes"})["id"]
	tag := call("task_tag_edit", map[string]any{"action": "create", "name": "Release", "context_id": project})["id"]
	source := exactTaskSource(f.citation)
	mark := call("context_mark", map[string]any{"action": "attach", "scope": "conversation", "context_id": project, "evidence": source.Ref})
	if mark["author"] != "agent:aluna" {
		t.Fatal(mark)
	}
	call("conversation_tag_edit", map[string]any{"action": "assign", "context_id": project, "conversation_id": mark["conversation_id"], "tag_id": tag})
	call("project_note_write", map[string]any{"action": "draft", "context_id": project, "topic": "One", "title": "Two", "body": "Draft", "request_id": "draft"})
	call("card_write", map[string]any{"action": "draft", "kind": "person", "title": "Current", "request_id": "card"})
	call("task_transition_source_correct", map[string]any{"task_id": taskReceipt.Ref.ID, "number": 1, "expected_source_version": 1, "source": source, "request_id": "correct"})

	owner.agent = ""
	f.client = testNoteClient(t, owner, "personal")
	anon := call("context_edit", map[string]any{"action": "create", "name": "Anonymous bound"})["id"]
	anonMark := call("context_mark", map[string]any{"action": "attach", "context_id": anon, "evidence": source.Ref})
	if anonMark["author"] != "agent/"+turnConversation {
		t.Fatal(anonMark)
	}
}

func TestMCPTaskTurnSnapshotAndReplay(t *testing.T) {
	f := newTaskFixture(t)
	var created model.BeliefReceipt
	first := f.task(f.project("Turn contract"), "create")
	f.call("memory_note", first, &created) // Standalone MCP clients can use an exact ref.
	closeTask := model.AgentNoteWrite{SpaceID: "personal", ContextID: first.ContextID, Action: "complete", ID: created.Ref.ID,
		SessionID: turnConversation, RequestID: "close", ExpectedRevision: created.Ref.Revision, Reason: "The owner asked to close it",
		TransitionSource: &model.TaskSourceChoice{Kind: model.TaskSourceOwnerTurn, Quote: "Close it"}}
	if got := f.call("memory_note", closeTask, nil); !strings.Contains(got, "turn_unavailable") {
		t.Fatal(got)
	}

	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	var options commandOptions
	if err := commandFlags("mcp", &options).Parse([]string{"--stdio", "--agent", "aluna", "--space", "personal", "--turn-file", path}); err != nil || options.turnFile != path {
		t.Fatal(err, options.turnFile)
	}
	owner := mcpOwner{data: f.env.data, timeout: options.timeout, agent: options.agent, turnFile: options.turnFile}
	window := testNoteClient(t, owner, options.space)
	f.client = window
	writeTurnFixture(t, path, ownerTurnFixture)
	res, err := f.client.CallTool(t.Context(), &mcp.CallToolParams{Name: "memory_note", Arguments: closeTask})
	if err != nil || res.IsError || len(res.Content) != 1 {
		t.Fatal(res, err)
	}
	var closed, fallback model.BeliefReceipt
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil || json.Unmarshal(structured, &closed) != nil || json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &fallback) != nil || !reflect.DeepEqual(closed, fallback) {
		t.Fatal(res, err)
	}
	if closed.Ref.ID != created.Ref.ID || closed.Ref.Revision != 2 || closed.Transition == nil ||
		*closed.Transition != (model.TaskTransitionReceipt{Number: 2, TaskStatus: model.TaskCompleted, SourceState: model.TaskSourcePending}) {
		t.Fatal(closed)
	}

	writeTurnFixture(t, path, wakeTurnFixture)
	var replay model.BeliefReceipt
	f.call("memory_note", closeTask, &replay)
	if !replay.Replayed || replay.Ref != closed.Ref || !reflect.DeepEqual(replay.Transition, closed.Transition) {
		t.Fatal(replay)
	}
	reopen := closeTask
	reopen.Action, reopen.RequestID, reopen.ExpectedRevision = "reopen", "reopen", 2
	reopen.Reason = "I found a remaining defect"
	reopen.TransitionSource = &model.TaskSourceChoice{Kind: model.TaskSourceAssistantTurn, Quote: "No final message yet"}
	f.call("memory_note", reopen, nil)
	reopen.TransitionSource.Quote = ""
	var opened model.BeliefReceipt
	f.call("memory_note", reopen, &opened)
	if opened.Transition == nil || *opened.Transition != (model.TaskTransitionReceipt{Number: 3, TaskStatus: model.TaskReopened, SourceState: model.TaskSourcePending}) {
		t.Fatal(opened)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.call("memory_note", closeTask, &replay)
	if !replay.Replayed || replay.Ref != closed.Ref || !reflect.DeepEqual(replay.Transition, closed.Transition) {
		t.Fatal(replay)
	}
	writeTurnFixture(t, path, `{"format":`)
	f.call("memory_note", closeTask, &replay)
	if !replay.Replayed || replay.Ref != closed.Ref || !reflect.DeepEqual(replay.Transition, closed.Transition) {
		t.Fatal(replay)
	}
	owner.agent = "codex"
	f.client = testNoteClient(t, owner, options.space)
	if got := f.call("memory_note", closeTask, nil); !strings.Contains(got, "turn_unavailable") {
		t.Fatal(got) // A distinct principal owns a distinct request ID namespace.
	}
	f.client = window
	changed := closeTask
	changed.TransitionSource = exactTaskSource(f.citation)
	if got := f.call("memory_note", changed, nil); !strings.Contains(got, "conflict") {
		t.Fatal(got)
	}
	edit := model.AgentNoteWrite{SpaceID: "personal", ContextID: first.ContextID, Action: "update", ID: created.Ref.ID,
		SessionID: turnConversation, RequestID: "edit", ExpectedRevision: 3, Due: new("2026-12-01")}
	badEdit := edit
	badEdit.TransitionSource = first.TransitionSource
	if got := f.call("memory_note", badEdit, nil); !strings.Contains(got, model.TaskFieldRule(model.ErrTransitionSourceAction)) {
		t.Fatal(got)
	}
	var edited model.BeliefReceipt
	f.call("memory_note", edit, &edited)
	if edited.Ref.Revision != 4 || edited.Transition != nil {
		t.Fatal(edited)
	}

	var history model.TaskHistoryPage
	f.call("task_history", map[string]any{"task_id": closed.Ref.ID, "limit": 2}, &history)
	if history.Task != edited.Ref || history.TaskStatus != model.TaskReopened || history.TransitionCount != 3 || history.NextBefore != 2 || len(history.Transitions) != 2 {
		t.Fatal(history)
	}
	for i, step := range history.Transitions {
		if step.Author != "agent:aluna" || step.Decision == nil || step.Source == nil || step.Source.Journal == nil {
			t.Fatal(step)
		}
		wantTurn, wantEvent := "t0008", ""
		if i == 1 {
			wantTurn, wantEvent = "t0007", "e000131"
		}
		key := model.TaskConversationKey{SpaceID: "personal", Provider: "aluna", Origin: "mac", ExternalID: "aluna:session:" + turnConversation}
		if *step.Decision != (model.TaskDecisionLocation{Conversation: key, TurnID: wantTurn}) ||
			*step.Source.Journal != (model.TaskJournalSource{Conversation: key, TurnID: wantTurn, EventExternalID: wantEvent}) {
			t.Fatal(step)
		}
	}
	f.call("task_history", map[string]any{"task_id": closed.Ref.ID, "before": history.NextBefore}, &history)
	if len(history.Transitions) != 1 || history.Transitions[0].Decision != nil || history.Transitions[0].SourceState != model.TaskSourceVerified {
		t.Fatal(history)
	}
}

func TestMCPTaskTurnRejectsUnavailableOrMismatchedFile(t *testing.T) {
	f := newTaskFixture(t)
	task := f.task(f.project("Validation"), "create")
	task.SessionID = turnConversation
	path := filepath.Join(t.TempDir(), turnConversation+".turn.json")
	f.client = testNoteClient(t, mcpOwner{data: f.env.data, timeout: 3 * time.Second, agent: "aluna", turnFile: path}, "personal")
	for _, tc := range []struct{ name, body, error string }{
		{"missing", "", "turn_unavailable"},
		{"invalid", `{"format":`, "turn_unavailable"},
		{"wrong version", strings.Replace(ownerTurnFixture, "aluna-turn/1", "aluna-turn/2", 1), "turn_unavailable"},
		{"wrong conversation", strings.Replace(ownerTurnFixture, turnConversation, "another-window", 1), "turn_mismatch"},
		{"wrong space", strings.Replace(ownerTurnFixture, "personal", "other-private-space", 1), "turn_mismatch"},
		{"missing origin", strings.Replace(ownerTurnFixture, `"mac"`, `""`, 1), "turn_origin_missing"},
		{"wakeup", wakeTurnFixture, "owner_message_absent"},
	} {
		if tc.body != "" {
			writeTurnFixture(t, path, tc.body)
		}
		input := task
		input.TransitionSource = &model.TaskSourceChoice{Kind: model.TaskSourceOwnerTurn}
		got := f.call("memory_note", input, nil)
		if !strings.Contains(got, tc.error) || strings.Contains(got, "other-private-space") {
			t.Fatalf("%s: %s", tc.name, got)
		}
		if tc.error == "turn_unavailable" {
			reason, hint, _ := strings.Cut(got, "\n")
			if reason != model.ErrTaskTurnUnavailable.Error() || hint != "Tell the owner the active turn is unavailable. Keep the selected source." {
				t.Fatalf("%s: %s", tc.name, got)
			}
		}
	}
	writeTurnFixture(t, path, `{"format":`)
	if got := f.call("memory_note", task, nil); !strings.Contains(got, "turn_unavailable") {
		t.Fatal(got) // A ref also requires a valid decision snapshot when configured.
	}
	writeTurnFixture(t, path, ownerTurnFixture)
	var receipt model.BeliefReceipt
	f.call("memory_note", task, &receipt)
	if receipt.Transition == nil || receipt.Transition.Number != 1 || receipt.Transition.SourceState != model.TaskSourceVerified {
		t.Fatal(receipt)
	}
	var history model.TaskHistoryPage
	f.call("task_history", map[string]string{"task_id": receipt.Ref.ID}, &history)
	if len(history.Transitions) != 1 || history.Transitions[0].Decision == nil || history.Transitions[0].Decision.TurnID != "t0007" {
		t.Fatal(history)
	}
}
