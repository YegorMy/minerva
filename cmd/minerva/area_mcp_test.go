package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"github.com/YegorMy/minerva/policy"
)

func TestAreaGraphMCP(t *testing.T) {
	f := newTaskFixture(t)
	left, right := f.project("backend"), f.project("microservices")
	req := model.ContextWrite{SpaceID: "personal", Action: "create", Name: "api", ParentIDs: []string{left, right}, RequestID: "create-api", Source: exactTaskSource(f.citation)}
	req.Source.Span = &f.citation.Span
	req.Source.Quote = f.citation.Quote
	var area model.OwnerContext
	f.call("context_edit", req, &area)
	if area.Receipt == nil || area.Receipt.AreaID != area.ID || len(area.ParentIDs) != 2 {
		t.Fatal(area)
	}
	for _, parent := range []string{"backend", "microservices"} {
		var m model.ContextMatches
		f.call("context_find", model.ContextLookup{SpaceID: "personal", Path: []string{parent, "api"}}, &m)
		if m.Exact == nil || m.Exact.ID != area.ID {
			t.Fatal(m)
		}
	}
	req.RequestID = "clash"
	var conflict struct{ Candidates []model.OwnerContext }
	if err := json.Unmarshal([]byte(f.call("context_edit", req, nil)), &conflict); err != nil || len(conflict.Candidates) != 1 || conflict.Candidates[0].ID != area.ID {
		t.Fatal(err, conflict)
	}
	req.RequestID = "wrong-quote"
	req.Name = "should not exist"
	req.Source.Quote = string(make([]byte, len(req.Source.Quote)))
	f.call("context_edit", req, nil)
	var m model.ContextMatches
	f.call("context_find", model.ContextLookup{SpaceID: "personal", Path: []string{"backend", req.Name}}, &m)
	if m.Exact != nil {
		t.Fatal(m)
	}
}

func TestAreaNameAmbiguityDoesNotSeedSurface(t *testing.T) {
	g := newGraphFixture(t)
	surfaced := func() int {
		return len(g.surface("Денис", func(r *model.SurfaceCardsRequest) { r.Context = "graphs" }))
	}
	if surfaced() != 2 {
		t.Fatal("fixture area did not bring the event")
	}
	parent := g.project("Unrelated")
	var unrelated model.OwnerContext
	g.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "Graphs", ParentIDs: []string{parent}, RequestID: "second-graphs", Source: &model.TaskSourceChoice{Kind: "self"}}, &unrelated)
	if surfaced() != 1 {
		t.Fatal("ambiguous area name brought the event")
	}
}

func TestAreaTreeFromWindowToMCP(t *testing.T) {
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:observer" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	parent, other := f.project("Разработка"), f.project("Сервисы")
	var api model.OwnerContext
	f.call("context_edit", model.ContextWrite{Action: "create", SpaceID: "personal", Name: "API", ParentIDs: []string{parent, other}, RequestID: "api", Source: &model.TaskSourceChoice{Kind: "self"}}, &api)
	var receipt model.BeliefReceipt
	f.call("memory_note", f.task(api.ID, "Открытое дело"), &receipt)
	f.call("memory_note", model.AgentNoteWrite{Action: "create", SpaceID: "personal", SessionID: "окно", ContextID: api.ID, RequestID: "pin", RecordKind: "instruction", Pinned: new(true), Statement: "Проверить лимиты", Citations: []model.NoteCitation{f.citation}}, &receipt)
	w := model.ProjectNoteWrite{Action: "publish", SpaceID: "personal", ContextID: api.ID, SessionID: "окно", RequestID: "published", Topic: "API", Title: "Порядок вызова", Body: "Текст", Citations: []model.NoteCitation{f.citation}}
	f.call("project_note_write", w, new(model.ProjectNoteReceipt))
	var memo model.MemoResult
	f.call("memory_memo", model.MemoRequest{SpaceID: "personal", ContextName: "API"}, &memo)
	for _, id := range []string{parent, other} {
		var g model.AreaTreeResult
		f.call("area_tree", model.AreaTreeRequest{AreaID: id, SpaceID: "personal"}, &g)
		if len(g.Children) != 1 || g.Children[0].ID != api.ID {
			t.Fatal(g)
		}
		row := g.Children[0]
		if row.OpenTasks != 1 || row.Notes != 1 || row.PublishedProjectNotes != 1 || !row.HasMemo || len(memo.Context.Entries) != 1 {
			t.Fatal(row, memo)
		}
	}
	f.client = namedNoteClient(t, f.env, "observer")
	var restricted model.AreaTreeResult
	f.call("area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: parent}, &restricted)
	if len(restricted.Children) != 1 || restricted.Children[0].Notes != 0 || restricted.Children[0].OpenTasks != 0 || restricted.Children[0].HasMemo {
		t.Fatal(restricted)
	}
	f.client = namedNoteClient(t, f.env, "aluna")
	window, err := ownerclient.OpenForAgent(t.Context(), f.env.data, "aluna")
	if err != nil {
		t.Fatal(err)
	}
	defer window.Close()
	req := model.AreaTreeRequest{SpaceID: "personal", AreaID: api.ID, View: "items", Limit: 1}
	first, err := window.AreaTree(t.Context(), req)
	if err != nil || len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatal(first, err)
	}
	req.Cursor = first.NextCursor
	f.client = namedNoteClient(t, f.env, "fable")
	if msg := f.call("area_tree", req, nil); !strings.Contains(msg, "first page") {
		t.Fatal(msg)
	}
	w.Action, w.RequestID, w.Title, w.Citations = "draft", "private", "Скрытый черновик", nil
	f.call("project_note_write", w, new(model.ProjectNoteReceipt))
	f.client = namedNoteClient(t, f.env, "aluna")
	items := first.Items
	for req.Cursor != "" {
		var page model.AreaTreeResult
		f.call("area_tree", req, &page)
		items = append(items, page.Items...)
		req.Cursor = page.NextCursor
	}
	var kinds []string
	for _, item := range items {
		if item.Title == w.Title || item.Placement.AreaID != api.ID || item.Placement.Actor == nil || *item.Placement.Actor != "agent:aluna" || item.Placement.Basis == nil || item.Placement.Basis.Kind != "self" || item.Placement.Version != 1 {
			t.Fatal(item)
		}
		kinds = append(kinds, item.Kind)
	}
	if !slices.Equal(kinds, []string{"note", "project_note", "task"}) {
		t.Fatal(items)
	}
	// A visible edit invalidates the same cursor at both entry points.
	f.call("memory_note", f.task(api.ID, "Второе дело"), &receipt)
	req.Cursor = first.NextCursor
	if _, err := window.AreaTree(t.Context(), req); !errors.Is(err, model.ErrAreaCursor) {
		t.Fatal(err)
	}
	if msg := f.call("area_tree", req, nil); !strings.Contains(msg, "first page") {
		t.Fatal(msg)
	}
}
