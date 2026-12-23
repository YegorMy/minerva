package main

import (
	"context"
	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSpaceTagToolsAndVisiblePages(t *testing.T) {
	var denied atomic.Value
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:observer" && r.ObjectID == denied.Load() {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	root := f.project("root")
	a := f.child("A", root)
	b := f.child("B", root)
	denied.Store(b)
	var note model.BeliefReceipt
	create := model.AgentNoteWrite{Action: "create", RecordKind: "decision", Statement: "Переносимый вывод", Citations: []model.NoteCitation{f.citation}, SpaceID: "personal", ContextID: a, SessionID: "fixture", RequestID: "note"}
	f.call("memory_note", create, &note)
	var task model.BeliefReceipt
	f.call("memory_note", f.task(a, "new task"), &task)
	var draft model.ProjectNoteReceipt
	f.call("project_note_write", model.ProjectNoteWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "draft", ContextID: a, Action: "draft", Topic: "draft", Title: "Личный черновик", Body: "Текст"}, &draft)
	var tagID string
	edit := func(kind, id, op string) {
		t.Helper()
		r := model.TagEdit{SpaceID: "personal", Kind: kind, ID: id, Op: op, Tag: "rust", RequestID: op + id, Source: &model.TaskSourceChoice{Kind: "self"}}
		var receipt model.TagReceipt
		f.call("tag_edit", r, &receipt)
		if receipt.Actor != "agent:aluna" || !receipt.Changed || receipt.TagID == "" || (tagID != "" && tagID != receipt.TagID) {
			t.Fatal(receipt)
		}
		tagID = receipt.TagID
	}
	for _, item := range []struct{ kind, id string }{{"area", a}, {"area", b}, {"note", note.Ref.ID}, {"project_note", draft.ID}, {"task", task.Ref.ID}} {
		edit(item.kind, item.id, "tag")
	}
	var page model.TagPage
	f.call("tag_find", model.TagFind{SpaceID: "personal", Tag: " ＲＵＳＴ "}, &page)
	if page.Total != 5 || page.TagID != tagID {
		t.Fatal(page)
	}
	f.client = namedNoteClient(t, f.env, "observer")
	q := model.TagFind{SpaceID: "personal", TagID: tagID, Limit: 1}
	var shown []string
	for {
		f.call("tag_find", q, &page)
		if page.Total != 3 || len(page.Items) != 1 {
			t.Fatal(page)
		}
		shown = append(shown, page.Items[0].ID)
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
	}
	if !slices.Equal(shown, []string{a, note.Ref.ID, task.Ref.ID}) {
		t.Fatal(shown)
	}
	var tree model.AreaTreeResult
	f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: root}, &tree)
	if len(tree.Children) != 1 || !slices.Equal(tree.Children[0].Tags, []string{"rust"}) || !strings.Contains(tree.Block, "rust") || len([]rune(tree.Block)) > 3000 {
		t.Fatal(tree)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	items := model.AreaTreeRequest{SpaceID: "personal", AreaID: a, View: "items", Limit: 1}
	f.call("area_tree", items, &tree)
	if tree.NextCursor == "" || !slices.Equal(tree.Items[0].Tags, []string{"rust"}) {
		t.Fatal(tree)
	}
	items.Cursor = tree.NextCursor
	edit("task", task.Ref.ID, "untag")
	f.call("area_tree", items, &tree)
	if len(tree.Items) != 1 || tree.Items[0].ID != task.Ref.ID || len(tree.Items[0].Tags) != 0 {
		t.Fatal(tree)
	}
	change := model.AgentNoteWrite{SpaceID: "personal", SessionID: "fixture", RequestID: "title", Action: "update", ID: note.Ref.ID, ExpectedRevision: 1, Statement: "Новое имя", Citations: create.Citations}
	f.call("memory_note", change, &note)
	if msg := f.call("area_tree", items, nil); !strings.Contains(msg, "area_cursor") {
		t.Fatal(msg)
	}
}

func TestMovedNoteCurrentHomeAndReadOnlyReplay(t *testing.T) {
	var readOnly, invisible atomic.Value
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:aluna" && (r.ObjectID == invisible.Load() || (r.Operation == policy.MemoryWrite && r.ObjectID == readOnly.Load())) {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	a, b, c, d := f.project("a"), f.project("b"), f.project("c"), f.project("d")
	create := model.AgentNoteWrite{SpaceID: "personal", SessionID: "fixture", ContextID: a, RequestID: "create", Action: "create", Statement: "кориандр", Citations: []model.NoteCitation{f.citation}}
	var saved model.BeliefReceipt
	f.call("memory_note", create, &saved)
	owner := model.Auth{Principal: "owner", Owner: true}
	if _, err := f.svc.BuildBeliefIndex(t.Context(), owner, model.BuildRequest{SpaceID: "personal", Kind: model.GenerationBeliefLexical}); err != nil {
		t.Fatal(err)
	}
	r := model.AreaMove{SpaceID: "personal", Kind: "note", ID: saved.Ref.ID, RequestID: "ab", ToAreaID: b, ExpectedPlacementVersion: new(int64(1)), Source: &model.TaskSourceChoice{Kind: "self"}}
	var first model.AreaMoveReceipt
	f.call("area_move", r, &first)
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "merge", ID: b, TargetID: c, RequestID: "bc", Source: r.Source}, new(model.OwnerContext))
	opened, err := f.svc.OpenMemory(t.Context(), owner, saved.Ref)
	if err != nil || !slices.Equal(opened.Belief.HomeContexts, []string{c}) {
		t.Fatal(opened, err)
	}
	found, err := f.svc.Recall(t.Context(), owner, model.RecallRequest{SpaceID: "personal", Queries: []string{"кориандр"}})
	if err != nil || len(found.Items) != 1 || !slices.Equal(found.Items[0].HomeContexts, []string{c}) {
		t.Fatal(found, err)
	}
	history, err := f.svc.BeliefHistory(t.Context(), owner, r.ID)
	if err != nil || !slices.Equal(history[0].HomeContexts, []string{a}) {
		t.Fatal(history, err)
	}
	f.call("memory_note", create, &saved)
	if !saved.Replayed {
		t.Fatal(saved)
	}
	update := create
	update.ContextID, update.Action, update.ID, update.RequestID, update.ExpectedRevision = c, "update", r.ID, "update", 1
	f.call("memory_note", update, &saved)
	later := r
	later.RequestID, later.ToAreaID, later.ExpectedPlacementVersion = "cd", d, new(int64(2))
	f.call("area_move", later, new(model.AreaMoveReceipt))
	readOnly.Store(d)
	var replay model.AreaMoveReceipt
	f.call("area_move", r, &replay)
	if !reflect.DeepEqual(replay, first) {
		t.Fatal(first, replay)
	}
	later.ToAreaID, later.RequestID, later.ExpectedPlacementVersion = a, "da", new(int64(3))
	if msg := f.call("area_move", later, nil); !strings.Contains(msg, "denied") {
		t.Fatal(msg)
	}
	invisible.Store(r.ID)
	if msg := f.call("area_move", r, nil); !strings.Contains(msg, "not_found") || strings.Contains(msg, b) {
		t.Fatal(msg)
	}
}
