package sqlite

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func navProjects() model.ProjectMap {
	return model.ProjectMap{Version: model.ProjectMapVersion, Projects: []model.Project{{ID: "minerva", Label: "Minerva", Aliases: []model.ProjectAlias{{Origin: "o", CWDPrefix: "/work/minerva"}}}}}
}

func TestNodesOwnerMapFacetsPagingAndNoBodyScan(t *testing.T) {
	f := navFixture(t)
	projects := navProjects()
	root, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "root"}}, projects)
	if err != nil || root.Node.SourceCount != 3 || root.Children.Total != 2 {
		t.Fatal(root, err)
	}
	project := root.Children.Items[0]
	if project.Ref.ProjectID != "minerva" || project.SourceCount != 2 || project.Providers["fix"] != 1 || project.Providers["alt"] != 1 {
		t.Fatal("cross-provider project/prefix boundary broken", project)
	}
	page, err := f.s.ListNodes(f.ctx, owner, model.NodeListRequest{SpaceID: "a", Parent: project.Ref, Limit: 1}, projects)
	if err != nil || len(page.Items) != 1 || page.Total != 2 || !page.Truncated {
		t.Fatal("first page", page, err)
	}
	second, err := f.s.ListNodes(f.ctx, owner, model.NodeListRequest{SpaceID: "a", Parent: project.Ref, Limit: 1, Offset: 1}, projects)
	if err != nil || len(second.Items) != 1 || second.Truncated || second.Items[0].Ref == page.Items[0].Ref {
		t.Fatal("offset page repeated source", second, err)
	}
	filtered, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: project.Ref, Provider: "alt"}, projects)
	if err != nil || filtered.Node.SourceCount != 1 || filtered.Children.Total != 1 {
		t.Fatal("facet applied after counts", filtered, err)
	}
	// A corrupt event body cannot affect metadata-only root/project/workspace reads.
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body='not-json' WHERE event_id='root'`); err != nil {
		t.Fatal(err)
	}
	again, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: project.Ref}, projects)
	if err != nil || again.Node.SourceCount != 2 || again.Node.RecordCount != nil {
		t.Fatal("parent open scanned event bodies or invented aggregate", again, err)
	}
}

func TestNodesUnknownMixedAndExplicitOverride(t *testing.T) {
	f := navFixture(t)
	if _, err := f.s.db.Exec(`UPDATE conversation_workspace SET workspace=json_set(workspace,'$.cwd_changed',json('true')) WHERE conversation_id='c3'`); err != nil {
		t.Fatal(err)
	}
	projects := navProjects()
	ref := model.NodeRef{Kind: "project", ProjectID: "minerva"}
	p, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: ref}, projects)
	if err != nil || p.Node.SourceCount != 1 {
		t.Fatal("mixed session was assigned from its first CWD", p, err)
	}
	u, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "unassigned"}}, projects)
	if err != nil || u.Node.SourceCount != 2 || u.Node.MixedSources != 1 {
		t.Fatal("unknown/mixed hidden", u, err)
	}
	projects.Projects[0].SourceIDs = []string{"c3"}
	p, err = f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: ref}, projects)
	if err != nil || p.Node.SourceCount != 2 || p.Node.MixedSources != 1 {
		t.Fatal("owner override lost mixed provenance", p, err)
	}
	if _, err := f.s.db.Exec(`DELETE FROM conversation_workspace WHERE conversation_id='c2'`); err != nil {
		t.Fatal(err)
	}
	u, err = f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "unassigned"}}, projects)
	if err != nil || u.Node.UnknownWorkspaceSources != 1 || u.Children.Items[0].Ref.CWD != "" {
		t.Fatal("unknown workspace was guessed", u, err)
	}
	all, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "unassigned"}}, model.ProjectMap{})
	if err != nil || all.Node.SourceCount != 3 {
		t.Fatal("no map did not preserve unassigned sources", all, err)
	}
}

func TestNodeDaysPrecisionZonesAndSourceMetadataOnly(t *testing.T) {
	f := navFixture(t)
	r := model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "source", SourceID: "c1"}, Zone: "Europe/Moscow"}
	opened, err := f.s.OpenNode(f.ctx, owner, r, navProjects())
	if err != nil || opened.Node.RecordCount == nil || *opened.Node.RecordCount != 6 || opened.Children.Total != 4 {
		t.Fatal(opened, err)
	}
	counts := map[string]int{}
	for _, n := range opened.Children.Items {
		counts[n.Ref.Day] = *n.RecordCount
		day, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: n.Ref}, navProjects())
		if err != nil || day.Node.Ref != n.Ref || len(day.Children.Items) != 0 || len(day.Node.Anchors) == 0 {
			t.Fatal("day ref not openable", day, err)
		}
	}
	if !reflect.DeepEqual(counts, map[string]int{"2026-11-02": 3, "2026-11-03": 1, "2026-11-04": 1, "unknown": 1}) {
		t.Fatal("timezone/day/not_after semantics", counts)
	}
	if strings.Contains(jsonOf(opened), "needle") || strings.Contains(jsonOf(opened), "tail context") {
		t.Fatal("node returned source text")
	}
	// An instant near the DST boundary has the date of the requested IANA view.
	if _, err := f.s.db.Exec(`UPDATE event_revisions SET body=json_set(body,'$.occurred_at','2026-10-24T23:30:00Z') WHERE event_id='root'`); err != nil {
		t.Fatal(err)
	}
	r.Zone = "Europe/London"
	london, err := f.s.OpenNode(f.ctx, owner, r, navProjects())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range london.Children.Items {
		found = found || n.Ref.Day == "2026-10-25"
	}
	if !found {
		t.Fatal("DST midnight was grouped as UTC")
	}
}

func TestNodesProtectScopeDeletionAndDeniedDates(t *testing.T) {
	f := navFixture(t)
	projects := navProjects()
	for _, ref := range []model.NodeRef{{Kind: "project", ProjectID: "missing"}, {Kind: "source", SourceID: "missing"}, {Kind: "workspace", Origin: "o", CWD: "/missing"}, {Kind: "day", SourceID: "c1", Day: "2020-01-01", Zone: "UTC"}} {
		if _, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: ref}, projects); !errors.Is(err, model.ErrNotFound) {
			t.Fatal("unknown node became root", ref, err)
		}
	}
	if _, err := f.s.ListNodes(f.ctx, model.Auth{Principal: "other"}, model.NodeListRequest{SpaceID: "a"}, projects); !errors.Is(err, model.ErrDenied) {
		t.Fatal("foreign space disclosed", err)
	}
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == "chosen" {
			return model.ErrDenied
		}
		return nil
	})
	bad, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "source", SourceID: "c1"}}, projects)
	if !errors.Is(err, model.ErrDenied) || bad.Node.Ref.Kind != "" {
		t.Fatal("calendar made from denied subset", bad, err)
	}
	f.s.gate = nil
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "c2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.OpenNode(f.ctx, owner, model.NodeOpenRequest{SpaceID: "a", Node: model.NodeRef{Kind: "source", SourceID: "c2"}}, projects); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("deleted source still browseable", err)
	}
}
