package sqlite

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/policy"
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
	if _, err := f.s.db.Exec(migrationFixture(t, "areas_v34.sql") + `INSERT INTO owner_contexts VALUES ('root','a','Root','',NULL),('redirect','a','Former','','root');
 INSERT INTO owner_context_names VALUES ('a','root','Root','root'),('a','former','Former','root');`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	if count(t, f.s, "PRAGMA user_version") != 35 || count(t, f.s, "SELECT count(*) FROM pragma_foreign_key_check") != 0 {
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
