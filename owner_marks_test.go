package minerva_test

import (
	"errors"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestOwnerMarksScopeHistoryAndDelete(t *testing.T) {
	s := open(t, t.TempDir())
	ctx := t.Context()
	importFile(t, s, "home", transcript(t, message("one", "", "user", "coconut"), message("two", "one", "assistant", "pineapple")))
	first := search(t, s, "home", "coconut").Results[0]
	second := search(t, s, "home", "pineapple").Results[0]
	label := func(name string) string {
		t.Helper()
		m, e := s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "home", Action: "create", Name: name})
		if e != nil {
			t.Fatal(e)
		}
		return m.ID
	}
	atHome, travel := label("Дом"), label("Поездки")
	write := func(r model.MarkWrite) model.OwnerMark {
		t.Helper()
		r.SpaceID = "home"
		r.SessionID = "fixture"
		m, err := s.WriteOwnerMark(ctx, owner, r)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	read := func(r model.MarkLookup) model.MarkPage {
		t.Helper()
		r.SpaceID = "home"
		rows, err := s.FindOwnerMarks(ctx, owner, r)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	wide := write(model.MarkWrite{Action: "attach", ContextID: atHome, Evidence: &first.Ref, OwnConversationID: first.ConversationID})
	otherAnchor := write(model.MarkWrite{Action: "attach", ContextID: atHome, Evidence: &second.Ref, OwnConversationID: first.ConversationID})
	if otherAnchor != wide {
		t.Fatal("same conversation received two marks", wide, otherAnchor)
	}
	req := model.MarkWrite{Action: "attach", ContextID: travel, Evidence: &second.Ref, OwnConversationID: "different"}
	point := write(req)
	if dup := write(req); dup.ID != point.ID || dup.Revision != 1 {
		t.Fatal(dup)
	}
	if point.Scope != "point" || wide.Scope != "conversation" {
		t.Fatal(wide, point)
	}
	if m := read(model.MarkLookup{ConversationID: first.ConversationID}); len(m.Marks) != 1 || m.Marks[0].ID != wide.ID {
		t.Fatal(m)
	}
	if m := read(model.MarkLookup{Evidence: &first.Ref}); len(m.Marks) != 1 {
		t.Fatal(m)
	}
	if m := read(model.MarkLookup{Evidence: &second.Ref}); len(m.Marks) != 2 {
		t.Fatal(m)
	}
	if m := read(model.MarkLookup{ConversationID: "absent"}); m.Status != "not_imported" || len(m.Marks) != 0 {
		t.Fatal(m)
	}
	if _, err := s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "home", Action: "merge", ID: travel, TargetID: atHome}); err != nil {
		t.Fatal(err)
	}
	for _, m := range read(model.MarkLookup{Evidence: &second.Ref}).Marks {
		if m.ContextID != atHome {
			t.Fatal(m)
		}
	}
	remove := model.MarkWrite{Action: "remove", MarkID: point.ID, ExpectedRevision: 1}
	removed := write(remove)
	if dup := write(remove); dup.Revision != 2 || dup.Active {
		t.Fatal(dup)
	}
	if m := read(model.MarkLookup{Evidence: &second.Ref}); len(m.Marks) != 1 {
		t.Fatal(m)
	}
	if m := read(model.MarkLookup{MarkID: point.ID}); len(m.Marks) != 2 || m.Marks[1] != removed {
		t.Fatal(m)
	}
	req.SpaceID = "home"
	req.SessionID = "fixture"
	if _, err := s.WriteOwnerMark(ctx, owner, req); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	req.ExpectedRevision = 2
	if m := write(req); m.Revision != 3 || m.ID != point.ID {
		t.Fatal(m)
	}
	raw, err := s.OpenSource(ctx, owner, first.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeleteArtifact(ctx, owner, raw.ArtifactID); err != nil {
		t.Fatal(err)
	}
	if m := read(model.MarkLookup{ConversationID: first.ConversationID}); len(m.Marks) != 0 {
		t.Fatal(m)
	}
	if m := read(model.MarkLookup{MarkID: point.ID}); len(m.Marks) != 0 {
		t.Fatal(m)
	}
}
