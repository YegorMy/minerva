package sqlite

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

type areaFixture struct {
	*fx
	t   *testing.T
	seq int
}

func areas(t *testing.T) *areaFixture { return &areaFixture{fx: newFx(t), t: t} }
func (f *areaFixture) request(action, id, name, parent string) model.ContextWrite {
	f.seq++
	return model.ContextWrite{Action: action, ID: id, SpaceID: "a", Name: name, ParentID: parent, RequestID: fmt.Sprint(f.seq), Source: &model.TaskSourceChoice{Kind: "self"}}
}
func (f *areaFixture) edit(r model.ContextWrite) model.OwnerContext {
	f.t.Helper()
	result, err := f.s.WriteOwnerContext(f.ctx, owner, r)
	if err != nil {
		f.t.Fatal(r, err)
	}
	return result
}
func (f *areaFixture) area(name string, parents ...string) string {
	f.t.Helper()
	r := f.request("create", "", name, "")
	r.ParentIDs = parents
	return f.edit(r).ID
}
func (f *areaFixture) find(r model.ContextLookup) model.ContextMatches {
	f.t.Helper()
	r.SpaceID = "a"
	m, err := f.s.FindOwnerContexts(f.ctx, owner, r)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}
func (f *areaFixture) refused(r model.ContextWrite, want error) {
	f.t.Helper()
	before := count(f.t, f.s, "SELECT count(*) FROM area_changes")
	if _, err := f.s.WriteOwnerContext(f.ctx, owner, r); !errors.Is(err, want) {
		f.t.Fatalf("%s: got %v, want %v", r.Action, err, want)
	}
	if count(f.t, f.s, "SELECT count(*) FROM area_changes") != before {
		f.t.Fatal("failed edit recorded")
	}
}

func TestAreaGraphMigrationAndReplay(t *testing.T) {
	f := areas(t)
	if _, err := f.s.db.Exec(migrationFixture(t, "tags_v36.sql") + migrationFixture(t, "areas_v34.sql") + `INSERT INTO owner_contexts VALUES ('root','a','Root','',NULL),('redirect','a','Former','','root');
 INSERT INTO owner_context_names VALUES ('a','root','Root','root'),('a','former','Former','root');`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	if count(t, f.s, "PRAGMA user_version") != migrations.Version || count(t, f.s, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("invalid upgraded schema")
	}
	for _, req := range []model.ContextLookup{{ID: "redirect"}, {Name: "Former"}} {
		if x := f.find(req).Exact; x == nil || x.ID != "root" || len(x.ParentIDs) != 0 {
			t.Fatal(x)
		}
	}
	req := f.request("create", "", "A/B", "")
	req.ParentIDs = []string{"root"}
	first := f.edit(req)
	if first.Receipt == nil || first.Receipt.ChangeID == 0 {
		t.Fatal(first)
	}
	if x := f.find(model.ContextLookup{Path: []string{"Former", "A/B"}}).Exact; x == nil || x.ID != first.ID {
		t.Fatal(x)
	}
	f.edit(f.request("rename", first.ID, "New", ""))
	f.reopen()
	if replay := f.edit(req); !reflect.DeepEqual(replay, first) {
		t.Fatalf("receipt changed: %+v versus %+v", first, replay)
	}
	req.Name = "Other"
	req.ParentIDs = []string{"missing-parent"}
	f.refused(req, model.ErrRequestReused)
}

func TestAreaGraphEdgesAndNames(t *testing.T) {
	f := areas(t)
	a, b := f.area("one"), f.area("two")
	api := f.area("api", a, b)
	other := f.area("other", b)
	busy := f.area("busy", b)
	f.edit(f.request("alias", busy, "reserved", ""))
	for _, action := range []string{"rename", "alias"} {
		f.refused(f.request(action, api, "reserved", ""), model.ErrConflict)
	}
	f.area("other")
	f.refused(f.request("unlink", other, "", b), model.ErrConflict)
	f.refused(f.request("link", a, "", api), model.ErrAreaCycle)
	for _, parent := range []string{"one", "two"} {
		if x := f.find(model.ContextLookup{Path: []string{parent, "api"}}).Exact; x == nil || x.ID != api {
			t.Fatal(x)
		}
	}
	c := f.area("three")
	second := f.area("api", c)
	m := f.find(model.ContextLookup{Name: "api", Limit: 1})
	if m.Exact != nil || len(m.Candidates) != 1 || m.NextAfter == "" {
		t.Fatal(m)
	}
	more := f.find(model.ContextLookup{Name: "api", Limit: 1, AfterID: m.NextAfter})
	if len(more.Candidates) != 1 || m.Candidates[0].ID == more.Candidates[0].ID || more.NextAfter != "" {
		t.Fatal(more)
	}
	if _, err := f.s.ReadMemo(f.ctx, owner, model.MemoRequest{SpaceID: "a", ContextName: "api"}); !errors.Is(err, model.ErrAmbiguousArea) {
		t.Fatal(err)
	}
	f.edit(f.request("unlink", api, "", b))
	merge := f.request("merge", second, "", "")
	merge.TargetID = api
	f.edit(merge)
	if x := f.find(model.ContextLookup{ID: second}).Exact; x == nil || x.ID != api || len(x.ParentIDs) != 2 {
		t.Fatal(x)
	}
	if x := f.find(model.ContextLookup{Path: []string{"three", "api"}}).Exact; x == nil || x.ID != api {
		t.Fatal(x)
	}
}

func TestAreaGraphMergeAndConcurrentCycleRollback(t *testing.T) {
	f := areas(t)
	a := f.area("a")
	c := f.area("c", a)
	b := f.area("b", a, c)
	r := f.request("merge", a, "", "")
	r.TargetID = b
	f.refused(r, model.ErrAreaCycle)
	if x := f.find(model.ContextLookup{ID: a}).Exact; x == nil || x.ID != a {
		t.Fatal(x)
	}
	x, y := f.area("x"), f.area("y")
	result := make(chan error, 2)
	for _, req := range []model.ContextWrite{f.request("link", x, "", y), f.request("link", y, "", x)} {
		go func() { _, err := f.s.WriteOwnerContext(f.ctx, owner, req); result <- err }()
	}
	e1, e2 := <-result, <-result
	if !((e1 == nil && errors.Is(e2, model.ErrAreaCycle)) || (e2 == nil && errors.Is(e1, model.ErrAreaCycle))) {
		t.Fatal(e1, e2)
	}
}

func TestAreaGraphDiamondAndVisibility(t *testing.T) {
	f := areas(t)
	root := f.area("root")
	leaf := root
	path := []string{"root"}
	for i := range 20 {
		a, b := fmt.Sprintf("a%02d", i), fmt.Sprintf("b%02d", i)
		join := fmt.Sprintf("j%02d", i)
		left, right := f.area(a, leaf), f.area(b, leaf)
		leaf = f.area(join, left, right)
		path = append(path, b, join)
	}
	if x := f.find(model.ContextLookup{Path: path}).Exact; x == nil || x.ID != leaf || len(x.Path) != 41 || x.Path[1] != "a00" {
		t.Fatal(x)
	}
	if count(t, f.s, "SELECT count(*) FROM owner_contexts") != 61 || count(t, f.s, "SELECT count(*) FROM area_edges") != 80 {
		t.Fatal("unexpected diamond")
	}
	catalog := model.ContextLookup{Limit: 12}
	seen := map[string]bool{}
	for {
		page := f.find(catalog)
		if page.NextAfter != "" {
			t.Fatal("catalog returned legacy name cursor")
		}
		for _, row := range page.Candidates {
			if seen[row.ID] {
				t.Fatal("duplicate in diamond catalog", row.ID)
			}
			seen[row.ID] = true
		}
		catalog.Cursor = page.NextCursor
		if catalog.Cursor == "" {
			break
		}
	}
	memo, err := f.s.ReadMemo(f.ctx, owner, model.MemoRequest{SpaceID: "a", ContextID: leaf, View: "window"})
	if err != nil || len(memo.SurfaceContextIDs) != 61 || memo.SurfaceContextIDs[0] != leaf || memo.SurfaceContextIDs[60] != root {
		t.Fatal(memo, err)
	}
	if len(seen) != 61 {
		t.Fatal(len(seen))
	}
	a, b := f.area("hidden"), f.area("visible")
	priv, pub := f.area("duplicate", a), f.area("duplicate", b)
	hiddenParent := f.area("also-hidden")
	f.edit(f.request("link", pub, "", hiddenParent))
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.ObjectID == priv || r.ObjectID == a || r.ObjectID == hiddenParent {
			return model.ErrDenied
		}
		return nil
	}))
	x := f.find(model.ContextLookup{Name: "duplicate"}).Exact
	if x == nil || x.ID != pub || !slices.Equal(x.ParentIDs, []string{b}) || !slices.Equal(x.Path, []string{"visible", "duplicate"}) {
		t.Fatal(x)
	}
	if got := f.find(model.ContextLookup{Path: []string{"hidden", "duplicate"}}); got.Exact != nil || len(got.Candidates) > 0 {
		t.Fatal(got)
	}
}

func TestAreaChangeCanceledBeforeCommit(t *testing.T) {
	f := areas(t)
	parent := f.area("project")
	req := f.request("create", "", "api", "")
	req.ParentIDs = []string{parent}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.s.faultBeforeCommit = func(op string) error {
		if op == "context.edit" {
			cancel()
		}
		return ctx.Err()
	}
	_, err := f.s.WriteOwnerContext(ctx, owner, req)
	f.s.faultBeforeCommit = nil
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if x := f.find(model.ContextLookup{Path: []string{"project", "api"}}); x.Exact != nil {
		t.Fatal(x)
	}
	if count(t, f.s, "SELECT count(*) FROM area_changes") != 1 || count(t, f.s, "SELECT count(*) FROM area_edges") != 0 {
		t.Fatal("canceled edit left a receipt or edge")
	}
	if x := f.edit(req); x.Receipt == nil {
		t.Fatal(x)
	}
}

func TestAreaReplayFromAnotherWindow(t *testing.T) {
	f := areas(t)
	req := f.request("create", "", "Отдел", "")
	req.SessionID = "window-one"
	first := f.edit(req)
	req.SessionID = "window-two"
	if got := f.edit(req); !reflect.DeepEqual(got, first) || count(t, f.s, "SELECT count(*) FROM area_changes") != 1 {
		t.Fatal(got)
	}
	req.Name = "Другой отдел"
	f.refused(req, model.ErrRequestReused)
}

func TestAreaHiddenRootAndMergeNeighbor(t *testing.T) {
	f := areas(t)
	from, to := f.area("Из"), f.area("В")
	privateRoot, privateChild := f.area("Личный"), f.area("Скрытый", from)
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.MemoryHistory && (r.ObjectID == privateRoot || r.ObjectID == privateChild) {
			return model.ErrDenied
		}
		return nil
	}))
	merge := f.request("merge", from, "", "")
	merge.TargetID = to
	for _, req := range []model.ContextWrite{{SpaceID: "a", Action: "create", Name: "Личный"}, merge} {
		before := count(t, f.s, "SELECT count(*) FROM area_changes")
		got, err := f.s.WriteOwnerContext(f.ctx, owner, req)
		if err != model.ErrConflict || got.ID != "" || count(t, f.s, "SELECT count(*) FROM area_changes") != before {
			t.Fatal(got, err)
		}
	}
	if f.find(model.ContextLookup{ID: from}).Exact.ID != from || count(t, f.s, "SELECT count(*) FROM area_edges") != 1 {
		t.Fatal("failed merge changed graph")
	}
}

func TestAreaCatalogAndNeighborPages(t *testing.T) {
	f := areas(t)
	a, b := f.area("А"), f.area("Б")
	root := f.area("Центр", a, b)
	for i := range 32 {
		req := f.request("create", "", fmt.Sprintf("%02d-%s", i, strings.Repeat("ж", 110)), "")
		req.ParentIDs = []string{root}
		req.Description = strings.Repeat("ч", 900)
		f.edit(req)
	}
	cat := model.ContextLookup{Limit: 5}
	seen := map[string]bool{}
	for {
		page := f.find(cat)
		for _, row := range page.Candidates {
			if seen[row.ID] {
				t.Fatal("catalog duplicate", row.ID)
			}
			seen[row.ID] = true
			if row.ID == root && (row.PrimaryParentID != a || len(row.ParentIDs) != 2) {
				t.Fatal(row)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cat.Cursor = page.NextCursor
	}
	if len(seen) != 35 {
		t.Fatal(len(seen))
	}
	tree := model.AreaTreeRequest{SpaceID: "a", AreaID: root, Limit: 50}
	clear(seen)
	first, err := f.s.AreaTree(f.ctx, owner, tree)
	if err != nil || len(first.Parents) != 2 || len(first.Children) == 0 || first.NextCursor == "" {
		t.Fatal(first, err)
	}
	for {
		page, err := f.s.AreaTree(f.ctx, owner, tree)
		if err != nil || utf8.RuneCountInString(page.Block) > 3000 || !strings.Contains(page.Block, page.NextCursor) {
			t.Fatal(page, err)
		}
		for _, row := range append(page.Parents, page.Children...) {
			if seen[row.ID] || strings.Contains(page.Block, row.ID) {
				t.Fatal(row)
			}
			seen[row.ID] = true
		}
		tree.Cursor = page.NextCursor
		if tree.Cursor == "" {
			break
		}
	}
	if len(seen) != 34 {
		t.Fatal(len(seen))
	}
	cat.Cursor = ""
	cat.Cursor = f.find(cat).NextCursor
	tree.Cursor = first.NextCursor
	f.area("Дополнение", root)
	if _, err := f.s.AreaTree(f.ctx, owner, tree); err != model.ErrAreaCursor {
		t.Fatal(err)
	}
	cat.SpaceID = "a"
	if _, err := f.s.FindOwnerContexts(f.ctx, owner, cat); err != model.ErrAreaCursor {
		t.Fatal(err)
	}
}

func TestAreaPageSurvivesHiddenParentAndChildEdits(t *testing.T) {
	f := areas(t)
	visibleRoot := f.area("Группа")
	center := f.area("Проект", visibleRoot)
	privateParent := f.area("Скрытый родитель")
	privateChild := f.area("Скрытый ребёнок")
	pub := f.area("Публичный", center)
	f.area("Ещё один", center)
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Auth.Principal == "reader" && (r.ObjectID == privateParent || r.ObjectID == privateChild) {
			return model.ErrDenied
		}
		return nil
	}))
	auth := model.Auth{Principal: "reader", Spaces: []string{"a"}}
	req := model.AreaTreeRequest{SpaceID: "a", AreaID: center, Limit: 2}
	page := func(cursor string) model.AreaTreeResult {
		t.Helper()
		r := req
		r.Cursor = cursor
		v, err := f.s.AreaTree(f.ctx, auth, r)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := page("")
	if first.NextCursor == "" || !strings.Contains(first.Block, "Areas around «Проект»") {
		t.Fatal(first)
	}
	second := page(first.NextCursor)
	f.edit(f.request("link", center, "", privateParent))
	f.edit(f.request("link", privateChild, "", center))
	f.edit(f.request("rename", privateParent, "Тайный", ""))
	f.edit(f.request("rename", privateChild, "Личный", ""))
	if !reflect.DeepEqual(page(""), first) || !reflect.DeepEqual(page(first.NextCursor), second) {
		t.Fatal("hidden edges changed visible rows or cursor")
	}
	f.edit(f.request("rename", pub, "Общий", ""))
	req.Cursor = first.NextCursor
	if _, err := f.s.AreaTree(f.ctx, auth, req); !errors.Is(err, model.ErrAreaCursor) {
		t.Fatal(err)
	}
}

func TestMemoOutlineOpensPathTooLongForOnePage(t *testing.T) {
	path := make([]string, 20)
	for i := range path {
		path[i] = strings.Repeat("a", 220)
	}
	e := model.MemoHeading{MemoHead: model.MemoHead{ContextID: "visible", NoteID: "pin", Revision: 1}, Name: "Лист", Path: path, Title: "Первая строка"}
	got := outlinePage([]model.MemoHeading{e}, 0, "cursor", nil)
	if len(got.Entries) != 1 || got.NextCursor != "" || !strings.Contains(got.Block, "Лист · context_id=visible") || strings.Contains(got.Block, "path=") || utf8.RuneCountInString(got.Block) > 3000 {
		t.Fatal(got)
	}
}
