package model

import (
	"encoding/json"
	"testing"
)

func TestProjectMapOwnerAliasesAndOverrides(t *testing.T) {
	m, err := ParseProjectMap([]byte(`{"version":"owner-project-map/1","projects":[{"id":"parent","label":"Parent","aliases":[{"origin":"mac","cwd_prefix":"/repo/"}]},{"id":"child","label":"Child","aliases":[{"origin":"mac","cwd_prefix":"/repo/sub"}],"source_ids":["explicit"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, origin, cwd, project, assignment string
		changed                              bool
	}{
		{"s", "mac", "/repo", "parent", "alias", false},
		{"s", "mac", "/repo/.worktrees/w", "parent", "alias", false},
		{"s", "mac", "/repo/sub/nested", "child", "alias", false},
		{"s", "mac", "/repo-other", "", "unassigned", false},
		{"s", "elsewhere", "/repo", "", "unassigned", false},
		{"s", "mac", "/repo/sub", "", "unassigned", true},
		{"explicit", "elsewhere", "", "child", "override", true},
	} {
		got, assignment := m.Resolve(tc.id, tc.origin, &Workspace{CWD: tc.cwd, CWDChanged: tc.changed})
		if got != tc.project || assignment != tc.assignment {
			t.Fatalf("%+v: %s/%s", tc, got, assignment)
		}
	}
	if got, assignment := m.Resolve("explicit", "mac", nil); got != "child" || assignment != "override" {
		t.Fatal("explicit unknown-workspace source was lost")
	}
	m.Projects[0].Label = "Renamed"
	if id, _ := m.Resolve("s", "mac", &Workspace{CWD: "/repo"}); id != "parent" {
		t.Fatal("project identity depended on label")
	}
}

func TestProjectMapRejectsAmbiguityAndInvalidFiles(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"version":"owner-project-map/2","projects":[]}`, `{"version":"owner-project-map/1","extra":1}`,
		`{"version":"owner-project-map/1","projects":[{"id":"a/b","label":"a"}]}`,
		`{"version":"owner-project-map/1","projects":[{"id":"a","label":"a"},{"id":"a","label":"again"}]}`,
		`{"version":"owner-project-map/1","projects":[{"id":"a","label":"a","source_ids":["s"]},{"id":"b","label":"b","source_ids":["s"]}]}`,
		`{"version":"owner-project-map/1","projects":[{"id":"a","label":"a","aliases":[{"origin":"mac","cwd_prefix":"/repo"}]},{"id":"b","label":"b","aliases":[{"origin":"mac","cwd_prefix":"/repo/"}]}]}`,
	} {
		if _, err := ParseProjectMap([]byte(raw)); err == nil {
			t.Fatal("invalid/ambiguous map accepted", raw)
		}
	}
}

func TestNodeRefsRejectAccidentalGlobalFallback(t *testing.T) {
	for _, ref := range []NodeRef{{}, {Kind: "future"}, {Kind: "root", SourceID: "s"}, {Kind: "project"}, {Kind: "source"}, {Kind: "source", SourceID: "s", ProjectID: "p"}, {Kind: "day", SourceID: "s", Day: "2026-02-30", Zone: "UTC"}, {Kind: "day", SourceID: "s", Day: "unknown", Zone: "Missing/Zone"}} {
		if (NodeOpenRequest{SpaceID: "a", Node: ref}).Validate() == nil {
			t.Fatal("invalid open ref accepted", ref)
		}
	}
	if (NodeListRequest{SpaceID: "a"}).Validate() != nil {
		t.Fatal("documented list root default rejected")
	}
	if (NodeListRequest{SpaceID: "a", Parent: NodeRef{SourceID: "s"}}).Validate() == nil {
		t.Fatal("malformed parent became root")
	}
	if (NodeListRequest{SpaceID: "a", Zone: "Local"}).Validate() == nil || (NodeRef{Kind: "day", SourceID: "s", Day: "unknown", Zone: "Local"}).Validate() == nil {
		t.Fatal("host-local timezone accepted instead of an explicit zone")
	}
	ref := NodeRef{Kind: "workspace", Origin: "mac"} // explicit unknown workspace, unassigned group
	b, _ := json.Marshal(ref)
	var again NodeRef
	if json.Unmarshal(b, &again) != nil || again != ref || again.Validate() != nil {
		t.Fatal("structured node reference did not round-trip")
	}
}
