package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva"
	"aluna/minerva/model"
	"aluna/minerva/policy"
)

func TestMCPConversationTagsAndMarkScopes(t *testing.T) {
	var hidden atomic.Pointer[string]
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if id := hidden.Load(); id != nil && r.Auth.Principal == "agent:aluna" && r.Operation == policy.SourceRead && r.ObjectID == *id {
			return model.ErrDenied
		}
		return nil
	})
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(gate))
	a, b, point := f.project("Research"), f.project("Planning"), f.project("Side notes")
	f.client = testNoteClient(t, mcpOwner{agent: "aluna", data: f.env.data, timeout: 3 * time.Second}, "personal")

	// The selected leaf remains n2. The point mark belongs to its sibling n3.
	forked := strings.TrimSuffix(evConv, "}}]") + `,"n3":{"id":"n3","message":{"id":"m3","author":{"role":"assistant"},"create_time":12,"content":{"content_type":"text","parts":["альтернатива про кедр"]}},"parent":"n1","children":[]}}}]`
	dir := filepath.Join(f.env.dir, "export")
	if err := os.WriteFile(filepath.Join(dir, "conversations.json"), []byte(forked), 0600); err != nil {
		t.Fatal(err)
	}
	owner := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	if _, err := f.svc.ImportPath(t.Context(), owner, "chatgpt", "web", "personal", dir); err != nil {
		t.Fatal(err)
	}
	var mainPage, sidePage model.SearchPage
	f.call("source_search", map[string]string{"text": "погоду"}, &mainPage)
	f.call("source_search", map[string]string{"text": "кедр"}, &sidePage)
	if len(mainPage.Results) != 1 || len(sidePage.Results) != 1 {
		t.Fatal(mainPage, sidePage)
	}
	main, side := mainPage.Results[0], sidePage.Results[0]
	if side.ConversationID != main.ConversationID || side.Ref == main.Ref {
		t.Fatal(main, side)
	}

	// The legacy marks array and the two new fields describe the same visible rows.
	assertMarks := func(q model.MarkLookup, contexts []string, pointID string) {
		t.Helper()
		var p model.MarkPage
		f.call("context_marks", q, &p)
		got := make([]string, 0, len(p.ConversationContexts))
		for _, m := range p.ConversationContexts {
			if m.Scope != "conversation" || !slices.Contains(p.Marks, m) {
				t.Fatal(p)
			}
			got = append(got, m.ContextID)
		}
		slices.Sort(got)
		slices.Sort(contexts)
		if !slices.Equal(got, contexts) || p.ConversationID != main.ConversationID {
			t.Fatal(p, contexts)
		}
		if pointID == "" {
			if len(p.MessageMarks) != 0 || len(p.Marks) != len(got) {
				t.Fatal(p)
			}
		} else if len(p.MessageMarks) != 1 || p.MessageMarks[0].ID != pointID || p.MessageMarks[0].Scope != "point" ||
			len(p.Marks) != len(got)+1 || !slices.Contains(p.Marks, p.MessageMarks[0]) {
			t.Fatal(p)
		}
	}
	whole := model.MarkLookup{SpaceID: "personal", ConversationID: main.ConversationID}
	onSide := model.MarkLookup{SpaceID: "personal", Evidence: &side.Ref}
	onMain := model.MarkLookup{SpaceID: "personal", Evidence: &main.Ref}
	assertMarks(whole, nil, "")
	attach := func(project, scope string, ref model.SourceRef, revision int64) model.OwnerMark {
		t.Helper()
		var mark model.OwnerMark
		f.call("context_mark", model.MarkWrite{SpaceID: "personal", Action: "attach", ContextID: project,
			Evidence: &ref, Scope: scope, SessionID: "fixture", ExpectedRevision: revision}, &mark)
		return mark
	}
	pin := attach(point, "point", side.Ref, 0)
	boundA := attach(a, "conversation", main.Ref, 0)
	attach(b, "conversation", main.Ref, 0)
	assertMarks(whole, []string{a, b}, "")
	assertMarks(onSide, []string{a, b}, pin.ID)
	assertMarks(onMain, []string{a, b}, "")

	tagA, tagB, tagPoint := f.tag(a, "Shipping"), f.tag(b, "Shipping"), f.tag(point, "Shipping")
	if tagA.ID == tagB.ID {
		t.Fatal("projects share tag IDs")
	}
	write := func(project, tag, action, wantError string) {
		t.Helper()
		args := map[string]string{"context_id": project, "tag_id": tag, "conversation_id": main.ConversationID, "session_id": "fixture", "action": action}
		if wantError != "" {
			if got := f.call("conversation_tag_edit", args, nil); !strings.Contains(got, wantError) {
				t.Fatal(got)
			}
			return
		}
		var receipt model.ConversationTagAssignment
		f.call("conversation_tag_edit", args, &receipt)
		if receipt.ConversationID != main.ConversationID || receipt.Tag.ID != tag || receipt.Assigned != (action == "assign") {
			t.Fatal(receipt)
		}
	}
	list := func(project, field, value, tagID string, want int) {
		t.Helper()
		var page model.TaggedConversationPage
		f.call("conversation_tag_list", map[string]string{"context_id": project, field: value}, &page)
		if page.Tag.ID != tagID || len(page.Conversations) != want || (want > 0 && (page.Conversations[0].ConversationID != main.ConversationID ||
			page.Conversations[0].Title != main.Title || page.Conversations[0].Provider != "chatgpt")) {
			t.Fatal(page)
		}
	}
	task := f.task(a, "Task-only tag")
	task.TagIDs = &[]string{tagA.ID}
	var savedTask model.BeliefReceipt
	f.call("memory_note", task, &savedTask)
	list(a, "tag_id", tagA.ID, tagA.ID, 0)
	write(point, tagPoint.ID, "assign", "conversation-wide mark") // A message mark does not bind the conversation.
	write(a, tagB.ID, "assign", "denied")                         // The tag name exists in both projects.
	write(a, tagA.ID, "assign", "")
	list(a, "tag_id", tagA.ID, tagA.ID, 1)
	list(b, "tag_name", tagB.Name, tagB.ID, 0)
	write(b, tagB.ID, "assign", "")
	list(b, "tag_name", strings.ToLower(tagB.Name), tagB.ID, 1)
	hidden.Store(&main.ConversationID)
	list(a, "tag_id", tagA.ID, tagA.ID, 0)
	hidden.Store(nil)
	write(a, tagA.ID, "remove", "")
	list(a, "tag_id", tagA.ID, tagA.ID, 0)
	list(b, "tag_id", tagB.ID, tagB.ID, 1)
	write(a, tagA.ID, "assign", "")

	var removed model.OwnerMark
	f.call("context_mark", model.MarkWrite{SpaceID: "personal", Action: "remove", MarkID: boundA.ID, ExpectedRevision: boundA.Revision, SessionID: "fixture"}, &removed)
	var history model.MarkPage
	f.call("context_marks", model.MarkLookup{SpaceID: "personal", MarkID: boundA.ID}, &history)
	if len(history.Marks) != 2 || !history.Marks[0].Active || history.Marks[1] != removed || len(history.ConversationContexts) != 0 || len(history.MessageMarks) != 0 {
		t.Fatal(history)
	}
	assertMarks(whole, []string{b}, "")
	assertMarks(onSide, []string{b}, pin.ID)
	list(a, "tag_id", tagA.ID, tagA.ID, 0)
	list(b, "tag_id", tagB.ID, tagB.ID, 1)
	var tasks model.TaskList
	f.call("task_list", map[string]string{"tag_name": tagA.Name}, &tasks)
	if tasks.Total != 1 || len(tasks.Tasks) != 1 || tasks.Tasks[0].Ref != savedTask.Ref {
		t.Fatal(tasks)
	}
	attach(a, "conversation", main.Ref, removed.Revision)
	list(a, "tag_id", tagA.ID, tagA.ID, 0)
	write(a, tagA.ID, "assign", "")
	list(a, "tag_id", tagA.ID, tagA.ID, 1)
}
