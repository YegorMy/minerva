package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestNamedAgentSelfTasks(t *testing.T) {
	f := newTaskFixture(t)
	project := f.project("Project")
	legacy := f.task(project, "legacy")
	legacy.Assignee = "agent"
	var receipt model.BeliefReceipt
	f.call("memory_note", legacy, &receipt)
	legacyID := receipt.Ref.ID
	self := f.task(project, "investigate")
	self.Assignee, self.Citations = "self", nil
	q := model.TaskListRequest{SpaceID: "personal", Assignee: "self"}
	f.call("memory_note", self, nil)
	f.call("task_list", q, nil)
	own := map[string]model.MemoryRef{}
	for _, name := range []string{"aluna", "codex"} {
		f.client = namedNoteClient(t, f.env, name)
		f.call("memory_note", self, &receipt)
		own[name] = receipt.Ref
		f.call("memory_note", self, &receipt)
		if !receipt.Replayed || receipt.Ref != own[name] {
			t.Fatal(receipt)
		}
	}
	if own["aluna"] == own["codex"] {
		t.Fatal("tasks collided")
	}

	update := self
	update.TransitionSource = nil
	update.Action, update.ID, update.ExpectedRevision, update.SessionID, update.RequestID = "update", own["aluna"].ID, 1, "new-session", "edit"
	f.call("memory_note", update, nil) // Codex cannot amend Aluna's self-task
	for name, ref := range own {
		f.client = namedNoteClient(t, f.env, name)
		var list model.TaskList
		f.call("task_list", q, &list)
		if list.Total != 1 || list.Tasks[0].Ref != ref || !list.Tasks[0].SelfAssigned || list.Tasks[0].Assignee != "agent:"+name {
			t.Fatal(list)
		}
		raw, err := json.Marshal(list.Tasks[0])
		if err != nil || strings.Contains(string(raw), `"source"`) {
			t.Fatal(string(raw), err)
		}
	}

	f.client = namedNoteClient(t, f.env, "aluna")
	var list model.TaskList
	q.Assignee = "agent"
	f.call("task_list", q, &list)
	if list.Total != 1 || list.Tasks[0].Ref.ID != legacyID || list.Tasks[0].SelfAssigned {
		t.Fatal(list)
	}
	var ext model.BeliefReceipt
	cited := f.task(project, "assigned")
	cited.Assignee = "agent:aluna"
	f.call("memory_note", cited, &ext)
	q.Assignee = cited.Assignee
	f.call("task_list", q, &list)
	if list.Total != 2 {
		t.Fatal(list)
	}
	q.Assignee = "self"
	f.call("task_list", q, &list)
	if list.Total != 1 || list.Tasks[0].Ref != own["aluna"] {
		t.Fatal(list)
	}
	for _, id := range []string{legacyID, ext.Ref.ID} {
		claim := update
		claim.ID, claim.Citations = id, []model.NoteCitation{f.citation}
		f.call("memory_note", claim, nil)
	}
	for _, who := range []string{"owner", "agent", "other:Sam", "agent:aluna", "agent:codex"} {
		missing := self
		missing.Assignee, missing.TransitionSource = who, nil
		f.call("memory_note", missing, nil)
	}
	decision := self
	decision.RecordKind = "decision"
	f.call("memory_note", decision, nil)

	update.Citations = []model.NoteCitation{f.citation}
	f.call("memory_note", update, &receipt)
	f.call("memory_note", update, &receipt)
	if !receipt.Replayed || receipt.Ref.Revision != 2 {
		t.Fatal(receipt)
	}
	h, err := f.svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, update.ID)
	if err != nil || len(h) != 2 {
		t.Fatal(h, err)
	}
	for _, b := range h {
		if b.Author != "agent:aluna" || b.RecordedAt.IsZero() || !b.Note.SelfAssigned {
			t.Fatal(b)
		}
		switch b.Revision {
		case 1:
			if b.Attribution != model.AttributionAssistant || b.Note.SessionID != self.SessionID || b.Note.RequestID != self.RequestID || len(b.Evidence) != 0 {
				t.Fatal(b)
			}
		case 2:
			if b.Attribution != model.AttributionUser || b.Note.SessionID != update.SessionID || b.Note.RequestID != update.RequestID || *b.Evidence[0].Span != f.citation.Span {
				t.Fatal(b)
			}
		}
	}
	update.RequestID = "conflicting-edit"
	f.call("memory_note", update, nil)
	update.ExpectedRevision, update.Citations, update.Statement = 2, nil, "different"
	f.call("memory_note", update, nil)
	update.Action, update.Statement, update.Reason, update.TransitionSource = "complete", "", "verified", exactTaskSource(f.citation)
	f.call("memory_note", update, &receipt)
	f.call("task_list", q, &list)
	if list.Total != 0 {
		t.Fatal(list)
	}
}
