package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/ownersocket"
	"github.com/YegorMy/minerva/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// scopeFixture: Team (Api, Docs under it) is the opened branch; Other (Secret
// under it) is the neighbor that must stay invisible.
type scopeFixture struct {
	*taskFixture
	team, api, docs, other, secret string
	full                           *mcp.ClientSession
}

func newScopeFixture(t *testing.T) *scopeFixture {
	f := &scopeFixture{taskFixture: newTaskFixture(t)}
	f.client = namedNoteClient(t, f.env, "aluna")
	f.full = f.client
	f.team, f.other = f.project("Team"), f.project("Other")
	f.api = f.child("Api", f.team)
	f.docs = f.child("Docs", f.api)
	f.secret = f.child("Secret", f.other)
	for _, id := range []string{f.team, f.api, f.docs, f.secret} {
		f.call("memory_note", f.task(id, "task-in-"+id), new(model.BeliefReceipt))
	}
	for _, id := range []string{"", f.api, f.secret} {
		f.call("memory_note", model.AgentNoteWrite{Action: "create", SpaceID: "personal", SessionID: "fixture", ContextID: id, RequestID: "pin-" + id, RecordKind: "instruction", Pinned: new(true), Statement: "pinned-in-" + id, Citations: []model.NoteCitation{f.citation}}, new(model.BeliefReceipt))
	}
	return f
}

func (f *scopeFixture) limited(areas string) *mcp.ClientSession {
	parsed, err := model.ParseAreas(areas)
	if err != nil {
		f.t.Fatal(err)
	}
	return testNoteClient(f.t, mcpOwner{data: f.env.data, timeout: 3 * time.Second, agent: "reader", areas: parsed}, "")
}

// as runs one tool call through the given client and returns the raw JSON text.
func (f *scopeFixture) as(cs *mcp.ClientSession, name string, in any) (string, bool) {
	f.t.Helper()
	res, err := cs.CallTool(f.t.Context(), &mcp.CallToolParams{Name: name, Arguments: in})
	if err != nil {
		f.t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// tasks lists the tasks one client sees, by statement.
func (f *scopeFixture) tasks(cs *mcp.ClientSession, in model.TaskListRequest) []string {
	f.t.Helper()
	in.SpaceID = "personal"
	text, isErr := f.as(cs, "task_list", in)
	var out model.TaskList
	if isErr || json.Unmarshal([]byte(text), &out) != nil {
		f.t.Fatal(text)
	}
	var got []string
	for _, task := range out.Tasks {
		got = append(got, task.Statement)
	}
	slices.Sort(got)
	return got
}

func (f *scopeFixture) names(cs *mcp.ClientSession, in model.ContextLookup) []string {
	f.t.Helper()
	in.SpaceID = "personal"
	text, isErr := f.as(cs, "context_find", in)
	var out model.ContextMatches
	if isErr || json.Unmarshal([]byte(text), &out) != nil {
		f.t.Fatal(text)
	}
	var got []string
	for _, c := range out.Candidates {
		got = append(got, c.Name)
	}
	if out.Exact != nil {
		got = append(got, out.Exact.Name)
	}
	slices.Sort(got)
	return got
}

func TestAreaScopeNestedBranchOnly(t *testing.T) {
	f := newScopeFixture(t)
	cs := f.limited(f.team + "/*")
	if got := f.names(f.full, model.ContextLookup{}); !slices.Contains(got, "Secret") {
		t.Fatal("full reader lost areas", got)
	}
	if got := f.names(cs, model.ContextLookup{}); !slices.Equal(got, []string{"Api", "Docs", "Team"}) {
		t.Fatal(got)
	}
	if got := f.names(cs, model.ContextLookup{Name: "Secret"}); len(got) != 0 {
		t.Fatal("closed area found by name", got)
	}
	if got := f.names(cs, model.ContextLookup{Name: "Docs"}); !slices.Equal(got, []string{"Docs"}) {
		t.Fatal(got)
	}
	var tree model.AreaTreeResult
	text, isErr := f.as(cs, "area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: f.api})
	if isErr || json.Unmarshal([]byte(text), &tree) != nil || len(tree.Parents) != 1 || len(tree.Children) != 1 {
		t.Fatal(text)
	}
	if _, isErr = f.as(cs, "area_tree", model.AreaTreeRequest{SpaceID: "personal", AreaID: f.secret}); !isErr {
		t.Fatal("closed area tree opened")
	}
}

func TestAreaScopeClosedAreaHasNoData(t *testing.T) {
	f := newScopeFixture(t)
	cs := f.limited(f.team + "/*")
	want := []string{"task-in-" + f.api, "task-in-" + f.docs, "task-in-" + f.team}
	slices.Sort(want)
	if got := f.tasks(cs, model.TaskListRequest{}); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if got := f.tasks(f.full, model.TaskListRequest{}); len(got) != 4 {
		t.Fatal("full reader lost tasks", got)
	}
	if text, isErr := f.as(cs, "task_list", model.TaskListRequest{SpaceID: "personal", ContextID: f.secret}); !isErr {
		t.Fatal(text)
	}
	// A task in the open branch related to one in the closed branch does not name it.
	var hidden model.BeliefReceipt
	f.call("memory_note", f.task(f.secret, "hidden-related"), &hidden)
	link := f.task(f.api, "links-out")
	var out model.BeliefReceipt
	f.call("memory_note", link, &out)
	link.Action, link.ID, link.ExpectedRevision, link.RequestID = "update", out.Ref.ID, 1, "link"
	link.RelatedAdd, link.TransitionSource = []string{hidden.Ref.ID}, nil
	f.call("memory_note", link, new(model.BeliefReceipt))
	if text, _ := f.as(f.full, "task_list", model.TaskListRequest{SpaceID: "personal"}); !strings.Contains(text, hidden.Ref.ID) {
		t.Fatal("full reader does not see the link", text)
	}
	text, _ := f.as(cs, "task_list", model.TaskListRequest{SpaceID: "personal"})
	if !strings.Contains(text, "links-out") || strings.Contains(text, "hidden-related") || strings.Contains(text, hidden.Ref.ID) {
		t.Fatal(text)
	}
	// A tag named in the closed branch finds nothing.
	tag := f.tag(f.secret, "hidden-tag")
	f.call("memory_note", func() model.AgentNoteWrite {
		w := f.task(f.secret, "tagged")
		w.TagIDs = &[]string{tag.ID}
		return w
	}(), new(model.BeliefReceipt))
	if got := f.tasks(f.full, model.TaskListRequest{TagName: "hidden-tag"}); len(got) != 1 {
		t.Fatal("full reader cannot find the tag", got)
	}
	if got := f.tasks(cs, model.TaskListRequest{TagName: "hidden-tag"}); got != nil {
		t.Fatal(got)
	}
	// The overview of a closed area is empty; the global memo is empty.
	for _, in := range []model.ContextOverviewRequest{{ContextID: f.secret}, {Name: "Secret"}} {
		in.SpaceID = "personal"
		text, _ = f.as(cs, "context_overview", in)
		if strings.Contains(text, "task-in-") || strings.Contains(text, "Secret") {
			t.Fatal(text)
		}
	}
	text, isErr := f.as(cs, "memory_memo", model.MemoRequest{SpaceID: "personal"})
	if isErr || strings.Contains(text, "pinned-in-") {
		t.Fatal(text)
	}
	if text, _ = f.as(f.full, "memory_memo", model.MemoRequest{SpaceID: "personal"}); !strings.Contains(text, "pinned-in-") {
		t.Fatal("full reader lost the global memo", text)
	}
	text, isErr = f.as(cs, "memory_memo", model.MemoRequest{SpaceID: "personal", ContextName: "Secret"})
	if strings.Contains(text, "pinned-in-"+f.secret) {
		t.Fatal(text)
	}
	text, _ = f.as(cs, "memory_memo", model.MemoRequest{SpaceID: "personal", ContextID: f.api})
	if !strings.Contains(text, "pinned-in-"+f.api) {
		t.Fatal(text)
	}
	// A published project note of a closed area gives no text.
	var published model.ProjectNoteReceipt
	f.call("project_note_write", model.ProjectNoteWrite{Action: "publish", SpaceID: "personal", ContextID: f.secret, SessionID: "fixture", RequestID: "pn", Topic: "T", Title: "Title", Body: "secret-body", Citations: []model.NoteCitation{f.citation}}, &published)
	if text, _ = f.as(cs, "project_note_read", model.ProjectNoteLookup{SpaceID: "personal", ContextID: f.secret}); strings.Contains(text, "Title") {
		t.Fatal(text)
	}
	if text, _ = f.as(cs, "project_note_read", model.ProjectNoteLookup{SpaceID: "personal", ID: published.ID}); strings.Contains(text, "secret-body") {
		t.Fatal(text)
	}
}

func TestAreaScopeOnlyThisArea(t *testing.T) {
	f := newScopeFixture(t)
	cs := f.limited(f.api)
	if got := f.names(cs, model.ContextLookup{}); !slices.Equal(got, []string{"Api"}) {
		t.Fatal(got)
	}
	if got := f.tasks(cs, model.TaskListRequest{}); !slices.Equal(got, []string{"task-in-" + f.api}) {
		t.Fatal(got)
	}
}

func TestAreaScopeFollowsTheGraph(t *testing.T) {
	f := newScopeFixture(t)
	cs := f.limited(f.team + "/*")
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "unlink", ID: f.api, ParentID: f.team, RequestID: "unlink", Source: &model.TaskSourceChoice{Kind: "self"}}, new(model.OwnerContext))
	if got := f.names(cs, model.ContextLookup{}); !slices.Equal(got, []string{"Team"}) {
		t.Fatal("detached area still shown", got)
	}
	// The only opened area merges into a closed one: nothing is left.
	only := f.limited(f.secret)
	if got := f.names(only, model.ContextLookup{}); !slices.Equal(got, []string{"Secret"}) {
		t.Fatal(got)
	}
	f.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "merge", ID: f.secret, TargetID: f.other, RequestID: "merge", Source: &model.TaskSourceChoice{Kind: "self"}}, new(model.OwnerContext))
	if got := f.names(only, model.ContextLookup{}); len(got) != 0 {
		t.Fatal(got)
	}
	if got := f.tasks(only, model.TaskListRequest{}); got != nil {
		t.Fatal(got)
	}
}

func TestAreaScopeEmptyListShowsNothing(t *testing.T) {
	f := newScopeFixture(t)
	empty := f.limited("")
	if got := f.names(empty, model.ContextLookup{}); len(got) != 0 {
		t.Fatal(got)
	}
	if got := f.tasks(empty, model.TaskListRequest{}); got != nil {
		t.Fatal(got)
	}
}

// socketCall sends one request over the owner socket with the given area limit.
func (f *scopeFixture) socketCall(areas map[string]bool, path, method string, params any) ownersocket.Response {
	f.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := connectOwner(f.t.Context(), f.env.data, commandOptions{timeout: 3 * time.Second})
	if err != nil || c == nil {
		f.t.Fatal(err)
	}
	defer c.Close()
	c.Areas = areas
	return c.Call(f.t.Context(), path, ownersocket.Request{ID: 1, Method: method, Params: raw, Agent: "reader"}, nil)
}

func TestAreaScopeClosedMethodsAndWrites(t *testing.T) {
	f := newScopeFixture(t)
	areas := map[string]bool{f.team: true}
	for _, c := range []struct {
		path, method string
		params       any
	}{
		{"/read", "source.search", map[string]string{"space_id": "personal", "text": "x"}},
		{"/read", "evidence.search", map[string]string{"space_id": "personal", "query": "x"}},
		{"/read", "task.history", map[string]string{"space_id": "personal", "task_id": "x"}},
		{"/read", "context.overview", map[string]string{"space_id": "personal", "conversation_id": "x"}}, // by conversation, no area
		{"/write", "context.edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "New"}},
		{"/write", "task_tag.edit", model.TaskTagWrite{SpaceID: "personal", ContextID: f.api, Action: "create", Name: "t"}},
	} {
		if res := f.socketCall(areas, c.path, c.method, c.params); res.Error != "denied" {
			t.Errorf("%s %s: %+v", c.path, c.method, res)
		}
	}
	// An older revision of a project note is closed even inside an open area.
	if res := f.socketCall(areas, "/read", "project_note.read", model.ProjectNoteLookup{SpaceID: "personal", ContextID: f.api, ID: "x", Revision: 1}); res.Error != "denied" {
		t.Errorf("old revision: %+v", res)
	}
	// An empty set arrives as an empty set, not as no limit.
	if res := f.socketCall(map[string]bool{}, "/read", "source.search", map[string]string{"space_id": "personal", "text": "x"}); res.Error != "denied" {
		t.Errorf("empty set: %+v", res)
	}
	if res := f.socketCall(nil, "/read", "source.search", map[string]string{"space_id": "personal", "text": "зимородок"}); res.Error != "" {
		t.Errorf("no limit: %+v", res)
	}
}

func TestAreaScopeMCPTools(t *testing.T) {
	f := newScopeFixture(t)
	list := func(cs *mcp.ClientSession) []string {
		var names []string
		for tool, err := range cs.Tools(f.t.Context(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		return names
	}
	want := []string{"area_tree", "context_find", "context_overview", "memory_memo", "project_note_read", "task_list"}
	if got := list(f.limited("")); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if got := list(f.full); len(got) <= len(want) || !slices.Contains(got, "search") || !slices.Contains(got, "memory_note") {
		t.Fatal(got)
	}
}

func TestParseAreas(t *testing.T) {
	for _, c := range []struct {
		in   string
		want map[string]bool
		bad  bool
	}{
		{in: "", want: map[string]bool{}},
		{in: "a", want: map[string]bool{"a": false}},
		{in: "a/*", want: map[string]bool{"a": true}},
		{in: "a,b/*", want: map[string]bool{"a": false, "b": true}},
		{in: "a,a/*", want: map[string]bool{"a": true}},
		{in: "a,,b", bad: true},
		{in: ",", bad: true},
		{in: "/*", bad: true},
	} {
		got, err := model.ParseAreas(c.in)
		if (err != nil) != c.bad || (err != nil && err != model.ErrInvalid) || !c.bad && (got == nil || len(got) != len(c.want)) {
			t.Errorf("%q: %v %v", c.in, got, err)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%q: %v", c.in, got)
			}
		}
	}
}
