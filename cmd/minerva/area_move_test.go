package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"github.com/YegorMy/minerva/policy"
)

func TestAreaMoveNoteAndConflict(t *testing.T) {
	f := newTaskFixture(t)
	f.client = namedNoteClient(t, f.env, "aluna")
	a, b, c := f.project("bishop"), f.project("Backend"), f.project("Архив")
	source := exactTaskSource(f.citation)
	source.Span = &f.citation.Span
	source.Quote = f.citation.Quote
	create := model.AgentNoteWrite{SpaceID: "personal", SessionID: "sess", RequestID: "decision", ContextID: a, Action: "create", RecordKind: "decision", Statement: "Решение", Citations: []model.NoteCitation{f.citation}, Pinned: new(true), PlacementSource: source}
	var belief model.BeliefReceipt
	f.call("memory_note", create, &belief)
	list := func(area string) []model.AreaItem {
		var result model.AreaTreeResult
		f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: area, View: "items"}, &result)
		return result.Items
	}
	fresh := list(a)
	if len(fresh) != 1 || fresh[0].Placement.Action != "created" || fresh[0].Placement.Version != 1 || fresh[0].Placement.Basis.Span == nil || *fresh[0].Placement.Basis.Span != f.citation.Span || *fresh[0].Placement.Actor != "agent:aluna" {
		t.Fatal(fresh)
	}
	move := model.AreaMove{SpaceID: "personal", Kind: "note", ID: belief.Ref.ID, ToAreaID: b, ExpectedPlacementVersion: new(int64(0)), RequestID: "move", Source: &model.TaskSourceChoice{Kind: "self"}}
	var stale model.PlacementConflict
	if err := json.Unmarshal([]byte(f.call("area_move", move, nil)), &stale); err != nil || stale.AreaID != a || stale.Version != 1 {
		t.Fatal(stale, err)
	}
	client, err := ownerclient.OpenForAgent(t.Context(), f.env.data, "aluna")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var clash *model.PlacementConflict
	if _, err := client.MoveAreaItem(t.Context(), move); !errors.Is(err, model.ErrConflict) || !errors.As(err, &clash) || *clash != stale {
		t.Fatal(err)
	}
	move.ExpectedPlacementVersion = &stale.Version
	var receipt model.AreaMoveReceipt
	f.call("area_move", move, &receipt)
	if receipt.Version != 2 || receipt.FromAreaID != a || receipt.ToAreaID != b || receipt.Actor != "agent:aluna" {
		t.Fatal(receipt)
	}
	now := list(b)
	if len(list(a)) != 0 || len(now) != 1 || now[0].Placement.FromAreaID != a || now[0].Placement.Action != "moved" || now[0].Placement.Version != 2 {
		t.Fatal(now)
	}
	for _, area := range []string{a, b} {
		var memo model.MemoResult
		f.call("memory_memo", model.MemoRequest{SpaceID: "personal", ContextID: area}, &memo)
		if (len(memo.Context.Entries) == 1) != (area == b) {
			t.Fatal(memo)
		}
		if area == b && (memo.Context.Entries[0].Ref != belief.Ref || memo.Context.Entries[0].Source != f.citation.Span) {
			t.Fatal(memo)
		}
	}
	// Editing the content inherits B despite the old revision still recording A.
	edit := model.AgentNoteWrite{SpaceID: "personal", SessionID: "sess", RequestID: "edit", Action: "update", ID: move.ID, ExpectedRevision: 1, Statement: "Новое решение"}
	f.call("memory_note", edit, &belief)
	if belief.Ref.Revision != 2 || list(b)[0].Placement.Version != 2 {
		t.Fatal(belief)
	}
	noop := move
	noop.RequestID, noop.ExpectedPlacementVersion = "noop", new(int64(2))
	var noReceipt model.AreaMoveReceipt
	f.call("area_move", noop, &noReceipt)
	if noReceipt.Version != 2 {
		t.Fatal(noReceipt)
	}
	type answer struct {
		receipt model.AreaMoveReceipt
		err     error
	}
	answers := make(chan answer, 2)
	for _, to := range []string{a, c} {
		attempt := noop
		attempt.ToAreaID, attempt.RequestID = to, "race-"+to
		go func() { got, err := client.MoveAreaItem(t.Context(), attempt); answers <- answer{got, err} }()
	}
	ok, lost := <-answers, <-answers
	if ok.err != nil {
		ok, lost = lost, ok
	}
	if ok.err != nil || ok.receipt.Version != 3 || !errors.As(lost.err, &clash) || clash.Version != 3 || clash.AreaID != ok.receipt.ToAreaID {
		t.Fatal(ok, lost)
	}
	for _, v := range []struct {
		r    model.AreaMove
		want model.AreaMoveReceipt
	}{{move, receipt}, {noop, noReceipt}} {
		got, err := client.MoveAreaItem(t.Context(), v.r)
		if err != nil || !reflect.DeepEqual(got, v.want) {
			t.Fatal(got, err)
		}
	}
	move.ToAreaID = c
	if _, err := client.MoveAreaItem(t.Context(), move); !errors.Is(err, model.ErrRequestReused) {
		t.Fatal(err)
	}
}

func TestAreaMoveTaggedTask(t *testing.T) {
	var hidden atomic.Value
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:observer" && r.ObjectID == hidden.Load() {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	a, b := f.project("A"), f.project("B")
	hidden.Store(a)
	tag := f.tag(a, "rust")
	task := f.task(a, "Проверить")
	task.TagIDs = &[]string{tag.ID}
	var saved model.BeliefReceipt
	f.call("memory_note", task, &saved)
	var before, after model.TaskHistoryPage
	hist := model.TaskHistoryRequest{SpaceID: "personal", TaskID: saved.Ref.ID}
	f.call("task_history", hist, &before)
	m := model.AreaMove{SpaceID: "personal", Kind: "task", ID: saved.Ref.ID, ToAreaID: b, RequestID: "task-move", ExpectedPlacementVersion: new(int64(1)), Source: &model.TaskSourceChoice{Kind: "self"}}
	f.call("area_move", m, new(model.AreaMoveReceipt))
	f.call("task_history", hist, &after)
	if !reflect.DeepEqual(before, after) {
		t.Fatal(before, after)
	}
	q := model.TaskListRequest{SpaceID: "personal", ContextID: b, TagName: "rust"}
	var tasks model.TaskList
	f.call("task_list", q, &tasks)
	if tasks.Total != 1 || len(tasks.Tasks[0].Tags) != 1 || tasks.Tasks[0].Tags[0].ID != tag.ID {
		t.Fatal(tasks)
	}
	f.client = namedNoteClient(t, f.env, "observer")
	f.call("task_list", q, &tasks)
	if tasks.Total != 0 {
		t.Fatal(tasks)
	}
	q.TagName = ""
	f.call("task_list", q, &tasks)
	if tasks.Total != 1 || len(tasks.Tasks[0].Tags) != 0 {
		t.Fatal(tasks)
	}
	var tree model.AreaTreeResult
	f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: b, View: "items"}, &tree)
	if len(tree.Items) != 1 || tree.Items[0].Placement.FromAreaID != "" {
		t.Fatal(tree)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	f.call("memory_note", model.AgentNoteWrite{SpaceID: "personal", SessionID: "task", RequestID: "close", Action: "complete", ID: m.ID, ExpectedRevision: 1, TransitionSource: exactTaskSource(f.citation), Reason: "Готово"}, &saved)
	if saved.Ref.Revision != 2 {
		t.Fatal(saved)
	}
}

func TestAreaMoveProjectNote(t *testing.T) {
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:observer" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	a, b := f.project("Старт"), f.project("Проект")
	draft := model.ProjectNoteWrite{SpaceID: "personal", ContextID: a, SessionID: "sess", RequestID: "draft", Action: "draft", Topic: "Рубрика", Title: "Отчёт", Body: "Текст"}
	var pn model.ProjectNoteReceipt
	f.call("project_note_write", draft, &pn)
	m := model.AreaMove{SpaceID: "personal", Kind: "project_note", ID: pn.ID, ToAreaID: b, RequestID: "move", ExpectedPlacementVersion: new(int64(0)), Source: exactTaskSource(f.citation)}
	f.client = namedNoteClient(t, f.env, "fable")
	if got := f.call("area_move", m, nil); !strings.Contains(got, "not_found") || strings.Contains(got, a) {
		t.Fatal(got)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	m.ExpectedPlacementVersion = new(int64(1))
	f.call("area_move", m, new(model.AreaMoveReceipt))
	f.call("project_note_write", draft, &pn)
	if !pn.Replayed || pn.ID != m.ID || pn.Revision != 1 {
		t.Fatal(pn)
	}
	pub := draft
	pub.ContextID, pub.ID, pub.RequestID, pub.Action, pub.ExpectedRevision = b, m.ID, "publish", "publish", 1
	pub.Citations = []model.NoteCitation{f.citation}
	f.call("project_note_write", pub, &pn)
	var tree model.AreaTreeResult
	f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: b, View: "items"}, &tree)
	if len(tree.Items) != 1 || tree.Items[0].Placement.FromAreaID != a || tree.Items[0].Placement.Version != 2 {
		t.Fatal(tree)
	}
	var project model.ProjectNotePage
	f.call("project_note_read", model.ProjectNoteLookup{SpaceID: "personal", ID: m.ID}, &project)
	if project.Note.Author != "agent:aluna" || project.Note.Topic != draft.Topic || project.Note.Body != draft.Body || len(project.Note.Sources) != 1 {
		t.Fatal(project)
	}
	f.client = namedNoteClient(t, f.env, "observer")
	f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: b, View: "items"}, &tree)
	if len(tree.Items) != 1 || tree.Items[0].Placement.Basis != nil || tree.Items[0].Placement.Version != 2 {
		t.Fatal(tree)
	}

}

func TestAreaNeighborCountKeepsCursorAndMemoPathLiteral(t *testing.T) {
	f := newTaskFixture(t)
	root := f.project("R&D <API>")
	a := f.child("A", root)
	b := f.child(`B"/\`, root)
	leaf := f.child("Leaf", b)
	req := model.AreaTreeRequest{SpaceID: "personal", AreaID: root, Limit: 1}
	var result model.AreaTreeResult
	f.call("area_tree", req, &result)
	if result.NextCursor == "" || result.Children[0].ID != a {
		t.Fatal(result)
	}
	req.Cursor = result.NextCursor
	f.call("memory_note", f.task(b, "added"), new(model.BeliefReceipt))
	f.call("area_tree", req, &result)
	if len(result.Children) != 1 || result.Children[0].OpenTasks != 1 || result.Children[0].ID != b {
		t.Fatal(result)
	}
	f.call("memory_note", model.AgentNoteWrite{SpaceID: "personal", ContextID: b, SessionID: "ss", RequestID: "pin", Action: "create", Pinned: new(true), Statement: "Открыть", Citations: []model.NoteCitation{f.citation}}, new(model.BeliefReceipt))
	var memo model.MemoResult
	f.call("memory_memo", model.MemoRequest{SpaceID: "personal", View: "window", ContextID: leaf}, &memo)
	const prefix = "\npath="
	_, rest, ok := strings.Cut(memo.AncestorOutline.Block, prefix)
	raw, _, _ := strings.Cut(rest, "\n")
	var path []string
	if !ok || !strings.Contains(raw, "R&D <API>") || json.Unmarshal([]byte(raw), &path) != nil {
		t.Fatal(raw)
	}
	f.call("memory_memo", model.MemoRequest{SpaceID: "personal", Path: &path}, &memo)
	if memo.Context.ContextID != b {
		t.Fatal(memo)
	}
}
