package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type taskFixture struct {
	t        *testing.T
	env      *evEnv
	svc      *minerva.Service
	client   *mcp.ClientSession
	citation model.NoteCitation
}

func newTaskFixture(t *testing.T) *taskFixture {
	t.Helper()
	return startTaskFixture(t, newEvEnv(t))
}

func startTaskFixture(t *testing.T, e *evEnv, opts ...minerva.Option) *taskFixture {
	t.Helper()
	svc, _ := startTestOwner(t, e, nil, nil, opts...)
	f := &taskFixture{t: t, env: e, svc: svc, client: noteClient(t, e)}
	f.citation = f.source("personal")
	return f
}

func (f *taskFixture) source(space string) model.NoteCitation {
	f.t.Helper()
	var matches model.SearchPage
	f.call("source_search", map[string]string{"space_id": space, "text": "зимородок"}, &matches)
	var page model.SourcePage
	f.call("source_around", model.SourceAroundRequest{Ref: matches.Results[0].Ref}, &page)
	part := page.Items[0].Parts[0]
	return model.NoteCitation{Span: part.Ref, Quote: part.Text}
}

func (f *taskFixture) call(name string, in, out any) string {
	f.t.Helper()
	result, err := f.client.CallTool(f.t.Context(), &mcp.CallToolParams{Name: name, Arguments: in})
	if err != nil || result.IsError != (out == nil) {
		f.t.Fatalf("%s: %v, %+v", name, err, result)
	}
	if out == nil {
		return result.Content[0].(*mcp.TextContent).Text
	}
	reflect.ValueOf(out).Elem().SetZero() // A new wire response may omit fields from the preceding result.
	if err = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), out); err != nil {
		f.t.Fatal(err)
	}
	return ""
}

func (f *taskFixture) project(name string) string {
	f.t.Helper()
	var project model.OwnerContext
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: name}, &project)
	return project.ID
}
func (f *taskFixture) tag(project, name string) model.TaskTag {
	f.t.Helper()
	var tag model.TaskTag
	f.call("task_tag_edit", model.TaskTagWrite{Action: "create", SessionID: "fixture", SpaceID: "personal", ContextID: project, Name: name, Description: new("fixture description")}, &tag)
	return tag
}
func exactTaskSource(c model.NoteCitation) *model.TaskSourceChoice {
	return &model.TaskSourceChoice{Kind: model.TaskSourceRef, Ref: &model.SourceRef{EventID: c.Span.EventID, Revision: c.Span.Revision}}
}

func (f *taskFixture) task(project, request string) model.AgentNoteWrite {
	return model.AgentNoteWrite{SpaceID: "personal", ContextID: project, Action: "create", SessionID: "fixture", RequestID: request, RecordKind: "commitment", Statement: request, Assignee: "owner", Citations: []model.NoteCitation{f.citation}, TransitionSource: exactTaskSource(f.citation)}
}

func TestTaskTagCatalogAndRevisions(t *testing.T) {
	f := newTaskFixture(t)
	a, b := f.project("A"), f.project("B")
	tag, foreign := f.tag(a, "Release"), f.tag(b, "release")
	other := f.tag(a, "infra")
	if tag.ID == foreign.ID || f.tag(a, "RELEASE").ID != tag.ID {
		t.Fatal("tag namespace or reuse")
	}
	var receipt, replay model.BeliefReceipt
	task := f.task(a, "first")
	task.TagIDs = &[]string{tag.ID, other.ID, tag.ID}
	task.Urgent = new(true)
	f.call("memory_note", task, &receipt)
	task.TagIDs = &[]string{other.ID, tag.ID}
	f.call("memory_note", task, &replay)
	if !replay.Replayed || replay.Ref != receipt.Ref {
		t.Fatal(replay)
	}
	task.Action, task.ID, task.ExpectedRevision, task.RequestID = "update", receipt.Ref.ID, 1, "preserve"
	task.Urgent, task.TagIDs, task.TransitionSource = nil, nil, nil
	f.call("memory_note", task, &receipt)
	task.Urgent, task.TagIDs, task.RequestID = new(false), &[]string{}, "clear"
	f.call("memory_note", task, nil) // stale CAS
	task.ExpectedRevision = 2
	f.call("memory_note", task, &receipt)
	h, err := f.svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, task.ID)
	if err != nil || len(h) != 3 || !h[0].Note.Urgent || !h[1].Note.Urgent || len(h[0].Note.TagIDs) != 2 || !slices.Equal(h[0].Note.TagIDs, h[1].Note.TagIDs) || h[2].Note.Urgent || len(h[2].Note.TagIDs) != 0 {
		t.Fatal(h, err)
	}
	task.RequestID, task.ExpectedRevision, task.TagIDs = "foreign", 3, &[]string{foreign.ID}
	if got := f.call("memory_note", task, nil); !strings.Contains(got, "tag_ids must name tags") || strings.Contains(got, foreign.ID) {
		t.Fatal(got)
	}
	note := f.task(a, "not-task")
	note.RecordKind, note.Assignee, note.Urgent, note.TransitionSource = "decision", "", new(false), nil
	if got := f.call("memory_note", note, nil); !strings.Contains(got, "commitment or plan") {
		t.Fatal(got)
	}
	note.Urgent, note.TagIDs = nil, &[]string{tag.ID}
	f.call("memory_note", note, nil)
	merge := model.ContextWrite{SpaceID: "personal", Action: "merge", ID: a, TargetID: b}
	f.call("context_edit", merge, nil)
	var tags model.TaskTagPage
	f.call("task_tag_list", model.TaskTagLookup{SpaceID: "personal", ContextID: a}, &tags)
	if len(tags.Tags) != 2 || tags.Tags[1].ID != tag.ID {
		t.Fatal("merge changed catalog", tags)
	}
	if got := f.call("task_tag_edit", model.TaskTagWrite{SessionID: "fixture", SpaceID: "personal", ContextID: a, Action: "rename", Name: "private-text"}, nil); !strings.Contains(got, "rename requires id") || strings.Contains(got, "private-text") {
		t.Fatal(got)
	}
	if got := f.call("task_tag_edit", model.TaskTagWrite{SessionID: "fixture", SpaceID: "personal", ContextID: a, Action: "rename", ID: tag.ID, Name: "Infra"}, nil); !strings.Contains(got, "conflict: tag name already exists") {
		t.Fatal(got)
	}
	var renamed model.TaskTag
	f.call("task_tag_edit", model.TaskTagWrite{SessionID: "fixture", SpaceID: "personal", ContextID: a, Action: "rename", ID: tag.ID, Name: "Shipping"}, &renamed)
	if renamed.ID != tag.ID || renamed.Description != tag.Description {
		t.Fatal(renamed)
	}
	var target model.OwnerContext
	f.call("context_edit", merge, &target)
	f.call("task_tag_list", model.TaskTagLookup{SpaceID: "personal", ContextID: a}, &tags)
	if len(tags.Tags) != 3 || tags.Tags[2].ID != tag.ID || tags.Tags[2].ContextID != b {
		t.Fatal(tags)
	}
	task.ContextID, task.RequestID, task.TagIDs = b, "after-merge", &[]string{tag.ID, foreign.ID}
	f.call("memory_note", task, &receipt)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, op := range []string{"task_tag.create", "task_tag.rename"} {
		var count int
		err = db.QueryRow("SELECT count(*) FROM audit_events WHERE operation=? AND principal=? AND json_extract(target_id,'$[0]')=? AND json_extract(target_id,'$[1]')=?", op, "agent/fixture", "fixture", tag.ID).Scan(&count)
		if err != nil || count != 1 {
			t.Fatal(op, count, err)
		}
	}
	if receipt.Ref.Revision != 4 {
		t.Fatal(receipt)
	}
}
