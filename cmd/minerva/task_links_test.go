package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestSymmetricTaskLinks(t *testing.T) {
	e := newEvEnv(t)
	if _, _, err := e.run("import", "--provider", "chatgpt", "--path", filepath.Join(e.dir, "export"), "--origin", "web", "--space", "other", "--progress", "never"); err != nil {
		t.Fatal(err)
	}
	var hiddenContext string
	gate := policy.GateFunc(func(_ context.Context, req policy.Request) error {
		if req.Auth.Principal == "restricted" && req.ObjectID == hiddenContext {
			return model.ErrDenied
		}
		return nil
	})
	f := startTaskFixture(t, e, minerva.WithPolicyGate(gate))
	a, b := f.project("A"), f.project("B")
	hiddenContext = b
	first, second := f.task(a, "one"), f.task(b, "two")
	second.Statement = strings.Repeat("я", 200)
	var one, two, result model.BeliefReceipt
	f.call("memory_note", first, &one)
	f.call("memory_note", second, &two)
	first.Action, first.ID, first.ExpectedRevision, first.RequestID = "update", one.Ref.ID, 1, "link"
	first.RelatedAdd, first.TransitionSource = []string{two.Ref.ID, two.Ref.ID}, nil
	f.call("memory_note", first, &result)
	if result.Ref.Revision != 2 {
		t.Fatal(result)
	}
	first.RelatedAdd = []string{two.Ref.ID}
	f.call("memory_note", first, &result)
	if !result.Replayed {
		t.Fatal("link retry not replayed")
	}
	var list model.TaskList
	f.call("task_list", model.TaskListRequest{SpaceID: "personal"}, &list)
	if len(list.Tasks) != 2 {
		t.Fatal(list)
	}
	for _, task := range list.Tasks {
		if len(task.Related) != 1 {
			t.Fatal(task)
		}
		n := task.Related[0]
		if task.Ref.ID == one.Ref.ID {
			if n.ID != two.Ref.ID || n.ContextID != b || n.ContextName != "B" || n.Closed || len([]rune(n.Statement)) != 160 {
				t.Fatal(n)
			}
		} else if n.ID != one.Ref.ID || task.Ref.Revision != 1 {
			t.Fatal(task)
		}
	}
	narrow, err := f.svc.ListTasks(t.Context(), model.Auth{Principal: "restricted", Spaces: []string{"personal"}}, model.TaskListRequest{SpaceID: "personal"})
	if err != nil || narrow.Total != 1 || len(narrow.Tasks) != 1 || len(narrow.Tasks[0].Related) != 0 {
		t.Fatal(narrow, err)
	}
	history, err := f.svc.BeliefHistory(t.Context(), model.Auth{Principal: "owner", Owner: true}, one.Ref.ID)
	if err != nil || len(history) != 2 || history[0].TaskLinks != nil || history[1].TaskLinks == nil || len(history[1].TaskLinks.Add) != 1 || history[1].TaskLinks.Add[0] != two.Ref.ID {
		t.Fatal(history, err)
	}
	second.Action, second.ID, second.ExpectedRevision, second.RequestID = "update", two.Ref.ID, 1, "unlink"
	second.RelatedRemove, second.TransitionSource = []string{one.Ref.ID}, nil
	f.call("memory_note", second, &result)
	first.RelatedAdd, first.RelatedRemove, first.RequestID = nil, []string{two.Ref.ID}, "stale"
	if msg := f.call("memory_note", first, nil); !strings.Contains(msg, "conflict") {
		t.Fatal(msg)
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "personal"}, &list)
	for _, task := range list.Tasks {
		if len(task.Related) > 0 {
			t.Fatal(task)
		}
	}
	first.ExpectedRevision, first.RelatedRemove, first.RelatedAdd, first.RequestID = 2, nil, []string{one.Ref.ID}, "self"
	f.call("memory_note", first, nil)
	first.RelatedAdd, first.RelatedRemove = []string{two.Ref.ID}, []string{two.Ref.ID}
	f.call("memory_note", first, nil)
	var other model.OwnerContext
	f.call("context_edit", model.ContextWrite{SpaceID: "other", Action: "create", Name: "outside"}, &other)
	abroad := f.task(other.ID, "foreign")
	foreignCitation := f.source("other")
	abroad.SpaceID, abroad.Citations, abroad.TransitionSource = "other", []model.NoteCitation{foreignCitation}, exactTaskSource(foreignCitation)
	f.call("memory_note", abroad, &result)
	first.RelatedAdd, first.RelatedRemove, first.RequestID = []string{two.Ref.ID, result.Ref.ID}, nil, "wrong-space"
	if msg := f.call("memory_note", first, nil); !strings.Contains(msg, "same space") {
		t.Fatal(msg)
	}
	var ov model.ContextOverview
	f.call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", ContextID: a}, &ov)
	if len(ov.Contexts[0].OpenTasks[0].Related) != 0 || ov.Contexts[0].OpenTasks[0].Ref.Revision != 2 {
		t.Fatal("partial link update", ov)
	}
	first.RelatedAdd, first.RequestID = []string{two.Ref.ID}, "relink"
	f.call("memory_note", first, &result)
	second.Action, second.RelatedRemove, second.ExpectedRevision, second.RequestID, second.Reason = "complete", nil, 2, "done", "finished"
	second.TransitionSource = exactTaskSource(f.citation)
	f.call("memory_note", second, &result)
	f.call("context_overview", model.ContextOverviewRequest{SpaceID: "personal", ContextID: a}, &ov)
	related := ov.Contexts[0].OpenTasks[0].Related
	if len(related) != 1 || related[0].ID != two.Ref.ID || !related[0].Closed {
		t.Fatal(related)
	}
	f.call("task_list", model.TaskListRequest{SpaceID: "personal"}, &list)
	if list.Total != 1 || len(list.Tasks) != 1 || len(list.Tasks[0].Related) != 1 || !list.Tasks[0].Related[0].Closed {
		t.Fatal(list)
	}
}
