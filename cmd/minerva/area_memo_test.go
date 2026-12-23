package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/ownerclient"
	"github.com/YegorMy/minerva/policy"
)

func (f *taskFixture) child(name string, parents ...string) string {
	f.t.Helper()
	var child model.OwnerContext
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: name, ParentIDs: parents, RequestID: "area-" + parents[0] + name, Source: &model.TaskSourceChoice{Kind: "self"}}, &child)
	return child.ID
}

func TestAreaMemoWindowOutlineAndPaths(t *testing.T) {
	var hiddenRoot atomic.Value
	f := startTaskFixture(t, newEvEnv(t), minerva.WithPolicyGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "agent:observer" && r.ObjectID == hiddenRoot.Load() {
			return model.ErrDenied
		}
		if r.Auth.Principal == "agent:blind" && r.Operation == policy.SourceRead {
			return model.ErrDenied
		}
		return nil
	})))
	f.client = namedNoteClient(t, f.env, "aluna")
	root := f.project("Компания/Юг")
	hiddenRoot.Store(root)
	left, right := f.child("API", root), f.child("Сервисы", root)
	twin := f.child("API", f.project("Другая компания"))
	leaf := f.child("Почта", left, right)
	pin := func(id, key, label string) {
		t.Helper()
		f.call("memory_note", model.AgentNoteWrite{Action: "create", SpaceID: "personal", ContextID: id, SessionID: "test", RequestID: key, RecordKind: "instruction", Pinned: new(true), Statement: label, Citations: []model.NoteCitation{f.citation}}, new(model.BeliefReceipt))
	}
	const body = "Полный текст, который приходит только при открытии."
	for _, id := range []string{root, left, right} {
		for i := range 9 {
			pin(id, fmt.Sprintf("%s-%d", id, i), fmt.Sprintf("Правило %d %s\n%s", i, strings.Repeat("я", 145), strings.Repeat(body, 12)))
		}
	}
	pin("", "global", "Общее правило")
	pin(leaf, "active", "Доставка")
	pin(twin, "twin", "Чужая ветка")
	client, err := ownerclient.OpenForAgent(t.Context(), f.env.data, "aluna")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	req := model.MemoRequest{SpaceID: "personal", ContextID: leaf, View: "window"}
	got, err := client.ReadMemo(t.Context(), req)
	if err != nil || len(got.Global.Entries) != 1 || got.Context == nil || got.Context.ContextID != leaf || len(got.Context.Entries) != 1 || got.AncestorOutline == nil {
		t.Fatal(got, err)
	}
	if !slices.Equal(got.SurfaceContextIDs, []string{leaf, left, right, root}) || len(got.OutlineHeads) != 27 {
		t.Fatal(got)
	}
	first := got.AncestorOutline
	if first.NextCursor == "" || len(first.Entries) == 0 || !strings.Contains(first.Block, `path=["Компания/Юг","API"]`) || strings.Contains(first.Block, left) {
		t.Fatal(first)
	}
	inspect := func(page *model.MemoOutline) {
		t.Helper()
		if len(page.Entries) == 0 || !strings.Contains(page.Block, "If the work touches one of these areas, open its memo") || strings.Contains(page.Block, body) || utf8.RuneCountInString(page.Block) > 3000 {
			t.Fatal(page)
		}
	}
	inspect(first)
	var opened model.MemoResult
	f.call("memory_memo", map[string]any{"space_id": "personal", "path": first.Entries[0].Path}, &opened)
	if opened.Context == nil || opened.Context.ContextID != left || opened.Context.Tokens < model.DefaultPinBudget || len(opened.Context.Entries) != 9 || !strings.Contains(opened.Context.Entries[0].Statement, body) {
		t.Fatal(opened)
	}
	if msg := f.call("memory_memo", map[string]string{"space_id": "personal", "context_name": "API"}, nil); !strings.Contains(msg, "conflict") {
		t.Fatal(msg)
	}

	all := slices.Clone(first.Entries)
	next := model.MemoRequest{SpaceID: "personal", ContextID: leaf, View: "outline", Cursor: first.NextCursor}
	for next.Cursor != "" {
		var page model.MemoResult
		f.call("memory_memo", next, &page)
		inspect(page.AncestorOutline)
		if page.Context != nil || page.Global.Budget != 0 || len(page.OutlineHeads) > 0 {
			t.Fatal(page)
		}
		all = append(all, page.AncestorOutline.Entries...)
		next.Cursor = page.AncestorOutline.NextCursor
	}
	if len(all) != len(got.OutlineHeads) {
		t.Fatal(len(all), len(got.OutlineHeads))
	}
	for i, row := range all {
		if row.MemoHead != got.OutlineHeads[i] {
			t.Fatal(i, row)
		}
	}
	last := all[len(all)-1]
	req.KnownOutline = &got.OutlineHeads
	same, err := client.ReadMemo(t.Context(), req)
	if err != nil || same.AncestorOutline.Block != "" {
		t.Fatal(same, err)
	}
	f.call("memory_note", model.AgentNoteWrite{SpaceID: "personal", Action: "update", ID: last.NoteID, ExpectedRevision: last.Revision, SessionID: "test", RequestID: "changed", Statement: "Новая первая строка\n" + body}, new(model.BeliefReceipt))
	changed, err := client.ReadMemo(t.Context(), req)
	if err != nil || len(changed.AncestorOutline.Entries) != 1 || changed.AncestorOutline.Entries[0].NoteID != last.NoteID || changed.AncestorOutline.Entries[0].Title != "Новая первая строка" {
		t.Fatal(changed, err)
	}
	next.Cursor = first.NextCursor
	if _, err = client.ReadMemo(t.Context(), next); !errors.Is(err, model.ErrAreaCursor) {
		t.Fatal(err)
	}
	rev := changed.AncestorOutline.Entries[0].MemoHead
	f.call("memory_note", model.AgentNoteWrite{SpaceID: "personal", Action: "update", ID: rev.NoteID, ExpectedRevision: rev.Revision, SessionID: "test", RequestID: "remove-pin", Pinned: new(false)}, new(model.BeliefReceipt))
	req.KnownOutline = &changed.OutlineHeads
	removed, err := client.ReadMemo(t.Context(), req)
	if err != nil || slices.Contains(removed.OutlineHeads, rev) || len(removed.OutlineHeads) != 26 || removed.AncestorOutline.Block != "" {
		t.Fatal(removed, err)
	}
	f.client = namedNoteClient(t, f.env, "observer")
	req.KnownOutline = nil
	var restricted model.MemoResult
	f.call("memory_memo", req, &restricted)
	if slices.Contains(restricted.SurfaceContextIDs, root) || strings.Contains(restricted.AncestorOutline.Block, "Компания/Юг") || !strings.Contains(restricted.AncestorOutline.Block, "context_id="+left) {
		t.Fatal(restricted)
	}
	f.call("memory_memo", model.MemoRequest{SpaceID: "personal", ContextID: left}, &opened)
	if len(opened.Context.Entries) != 9 {
		t.Fatal(opened)
	}
	f.client = namedNoteClient(t, f.env, "blind")
	f.call("memory_memo", req, &restricted)
	if len(restricted.OutlineHeads) != 0 || len(restricted.AncestorOutline.Entries) != 0 || len(restricted.Context.Entries) != 0 {
		t.Fatal(restricted)
	}
}

func TestAreaOwnOverviewAndSurface(t *testing.T) {
	g := newGraphFixture(t)
	f := g.taskFixture
	f.client = namedNoteClient(t, f.env, "aluna")
	a := f.child("API", g.projectID)
	other := f.child("API", f.project("Второй корень"))
	child := f.child("Сервис", a)
	parents := []string{a, other, g.projectID}
	for i, id := range []string{a, other, child, g.projectID} {
		req := f.task(id, fmt.Sprintf("работа-%d", i))
		req.Assignee = "self"
		req.Urgent = new(i != 0)
		f.call("memory_note", req, new(model.BeliefReceipt))
	}
	var list model.TaskList
	f.call("task_list", model.TaskListRequest{SpaceID: "personal", ContextID: a, Assignee: "self", Limit: 1}, &list)
	if list.Total != 1 || list.Truncated || len(list.Tasks) != 1 || list.Tasks[0].ContextID != a {
		t.Fatal(list)
	}
	ov, err := g.clientRPC.ContextOverview(t.Context(), model.ContextOverviewRequest{SpaceID: "personal", ContextID: a})
	if err != nil || len(ov.Contexts) != 1 || len(ov.Contexts[0].OpenTasks) != 1 || ov.Contexts[0].OpenTasks[0].Statement != "работа-0" {
		t.Fatal(ov, err)
	}
	fromArea := func(ids []string) []model.SurfaceCard {
		return g.surface("Денис", func(r *model.SurfaceCardsRequest) { r.ContextIDs = ids })
	}
	base := fromArea([]string{g.projectID})
	sameCards := func(got []model.SurfaceCard) bool {
		return slices.EqualFunc(base, got, func(a, b model.SurfaceCard) bool {
			return a.ID == b.ID && a.Why == b.Why && math.Abs(a.Weight-b.Weight) < 0.000001
		})
	}
	if len(base) != 2 || base[1].ID != g.event || !sameCards(fromArea(append(parents, g.projectID))) {
		t.Fatal(base)
	}
	if got := fromArea([]string{other}); len(got) != 1 || got[0].ID != g.person {
		t.Fatal(got)
	}
	for i := range 100 {
		parents = append(parents, f.project(fmt.Sprintf("Пустая %d", i)))
	}
	if got := fromArea(parents); !sameCards(got) {
		t.Fatal(got)
	}
}

func TestAttachUsesImportedChoiceEvent(t *testing.T) {
	g := newGraphFixture(t)
	a, b := g.project("A"), g.project("B")
	const conv = "20261123-010000-choices"
	lookup := func(n int) (model.SourceRef, error) {
		return g.clientRPC.LookupJournalEvent(t.Context(), "personal", "mac", conv, fmt.Sprintf("e%06d", n))
	}
	if _, err := lookup(4); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	g.journal("choices", []map[string]any{
		{"role": "owner", "kind": "message", "text": "до перехода"},
		{"role": "system", "kind": "area_select", "data": map[string]string{"context_id": a}},
		{"role": "system", "kind": "area_select", "turn_id": "", "data": map[string]string{"context_id": b}},
		{"role": "system", "kind": "area_select", "data": map[string]string{"context_id": a}},
		{"role": "owner", "kind": "message", "text": "после перехода"},
	})
	attach := func(area string, n int) model.OwnerMark {
		t.Helper()
		ref, err := lookup(n)
		if err != nil {
			t.Fatal(err)
		}
		m, err := g.clientRPC.WriteOwnerMark(t.Context(), model.MarkWrite{SpaceID: "personal", Action: "attach", ContextID: area, SessionID: conv, Evidence: &ref})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := attach(a, 3)
	second := attach(b, 4)
	if again := attach(a, 5); again != first {
		t.Fatal(first, again)
	}
	if again := attach(b, 4); again != second {
		t.Fatal(second, again)
	}
	evidence, err := lookup(4)
	if err != nil || second.Evidence != evidence || second.Scope != "conversation" {
		t.Fatal(second, err)
	}
	for _, n := range []int{2, 6} {
		ref, err := lookup(n)
		if err != nil {
			t.Fatal(err)
		}
		var page model.MarkPage
		g.call("context_marks", model.MarkLookup{SpaceID: "personal", Evidence: &ref}, &page)
		if !slices.Contains(page.ConversationContexts, second) {
			t.Fatal(page)
		}
	}
}

func TestMemoPathArgumentRules(t *testing.T) {
	f := newTaskFixture(t)
	for _, raw := range []string{`{"space_id":"personal","path":[]}`, `{"space_id":"personal","context_id":"x","path":["y"]}`} {
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		if msg := f.call("memory_memo", args, nil); !strings.Contains(msg, "path") {
			t.Fatal(msg)
		}
	}
}
