package main

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
)

func TestScopedAndGlobalTaskLists(t *testing.T) {
	f := newTaskFixture(t)
	a, b := f.project("Ops"), f.project("Infra")
	x, y := f.tag(a, "Release"), f.tag(b, "release")
	first := f.task(a, "rotate")
	first.Urgent = new(true)
	first.TagIDs = &[]string{x.ID}
	var receipt model.BeliefReceipt
	f.call("memory_note", first, &receipt)
	for i := 0; i < 9; i++ {
		f.call("memory_note", f.task(a, "ordinary"+strconv.Itoa(i)), &receipt)
	}
	late := f.task(a, "late")
	late.Due = new("2001-01-01")
	late.Urgent = new(true)
	f.call("memory_note", late, &receipt)
	late.RequestID, late.Statement, late.Urgent = "late-normal", "late-normal", nil
	f.call("memory_note", late, &receipt)
	agent := f.task(b, "release tool")
	agent.Assignee, agent.TagIDs = "agent", &[]string{y.ID}
	f.call("memory_note", agent, &receipt)
	var ov model.ContextOverview
	f.call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", ContextID: a, Limit: 1}, &ov)
	sec := ov.Contexts[0]
	if !sec.HasMore || len(sec.OpenTasks) != 1 || !sec.OpenTasks[0].Urgent || sec.OpenTasks[0].Statement != "rotate" || len(sec.OverdueTasks) != 1 || !sec.OverdueTasks[0].Urgent {
		t.Fatal(sec)
	}
	f.call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", Name: "Ops", TagID: x.ID}, &ov)
	sec = ov.Contexts[0]
	if sec.HasMore || len(sec.OpenTasks) != 1 || len(sec.OverdueTasks) != 0 || len(sec.OpenTasks[0].Tags) != 1 || sec.OpenTasks[0].Tags[0].ID != x.ID {
		t.Fatal(sec)
	}
	var tasks model.TaskList
	query := model.TaskListRequest{SpaceID: "personal", TagName: " RELEASE "}
	f.call("task_list", query, &tasks)
	if len(tasks.Tasks) != 2 || tasks.Tasks[0].ContextID != a || tasks.Tasks[1].ContextID != b || tasks.Tasks[0].Source != f.citation.Span {
		t.Fatal(tasks)
	}
	query.Urgent, query.Assignee = new(true), "owner"
	f.call("task_list", query, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].Statement != "rotate" {
		t.Fatal(tasks)
	}
	query.TagName = ""
	client, err := ownerclient.Open(t.Context(), f.env.data)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tasks, err = client.ListTasks(t.Context(), query)
	if err != nil || len(tasks.Tasks) != 2 || tasks.Tasks[0].ContextName != "Ops" {
		t.Fatal(tasks, err)
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "personal"}, &tasks)
	if len(tasks.Tasks) != 13 || tasks.Total != 13 || tasks.Truncated {
		t.Fatal("unfiltered count", len(tasks.Tasks))
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "personal", Limit: 1}, &tasks)
	if tasks.Total != 13 || !tasks.Truncated || len(tasks.Tasks) != 1 {
		t.Fatal(tasks)
	}
	if msg := f.call("task_list", model.TaskListRequest{SpaceID: "personal", Assignee: "private"}, nil); !strings.Contains(msg, "assignee must") || strings.Contains(msg, "private") {
		t.Fatal(msg)
	}
	if msg := f.call("task_list", model.TaskListRequest{SpaceID: "personal", TagName: " "}, nil); !strings.Contains(msg, "tag_name must") {
		t.Fatal(msg)
	}
	if msg := f.call("task_list", model.TaskListRequest{SpaceID: "personal", Limit: 201}, nil); !strings.Contains(msg, "200") {
		t.Fatal(msg)
	}
	agent.Action, agent.ID, agent.RequestID, agent.Reason, agent.ExpectedRevision, agent.TagIDs = "complete", receipt.Ref.ID, "close", "finished", 1, nil
	f.call("memory_note", agent, &receipt)
	f.call("task_list", model.TaskListRequest{SpaceID: "personal", TagName: "release"}, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].Statement != "rotate" {
		t.Fatal(tasks)
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "elsewhere"}, &tasks)
	if len(tasks.Tasks) != 0 {
		t.Fatal(tasks)
	}
	if _, err = f.svc.ListTasks(t.Context(), model.Auth{Principal: "another", Spaces: []string{"elsewhere"}}, query); err == nil {
		t.Fatal("unauthorized space returned")
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.env.data, "minerva.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var artifact string
	if err = db.QueryRow("SELECT artifact_id FROM event_revisions WHERE event_id=? AND revision=?", f.citation.Span.EventID, f.citation.Span.Revision).Scan(&artifact); err != nil {
		t.Fatal(err)
	}
	if _, err = f.svc.DeleteArtifact(t.Context(), model.Auth{Principal: "owner", Owner: true}, artifact); err != nil {
		t.Fatal(err)
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "personal"}, &tasks)
	if len(tasks.Tasks) != 0 {
		t.Fatal("returned tasks with deleted evidence")
	}
}
