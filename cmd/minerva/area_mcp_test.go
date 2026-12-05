package main

import (
	"encoding/json"
	"testing"

	"aluna/minerva/model"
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
	surfaced := func() int { return len(g.surface("", func(r *model.SurfaceCardsRequest) { r.Context = "graphs" })) }
	if surfaced() == 0 {
		t.Fatal("fixture context did not seed any card")
	}
	parent := g.project("Unrelated")
	var unrelated model.OwnerContext
	g.call("context_edit", model.ContextWrite{SpaceID: "personal", Action: "create", Name: "Graphs", ParentIDs: []string{parent}, RequestID: "second-graphs", Source: &model.TaskSourceChoice{Kind: "self"}}, &unrelated)
	if surfaced() != 0 {
		t.Fatal("ambiguous context seeded a card")
	}
}
