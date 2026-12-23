package minerva_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestOwnerContextCatalog(t *testing.T) {
	s := open(t, t.TempDir())
	ctx := t.Context()
	edit := func(r model.ContextWrite) model.OwnerContext {
		t.Helper()
		if r.SpaceID == "" {
			r.SpaceID = "home"
		}
		v, err := s.WriteOwnerContext(ctx, owner, r)
		if err != nil {
			t.Fatal(r, err)
		}
		return v
	}
	first := edit(model.ContextWrite{Action: "create", Name: "Café семейное", Description: "Отпуск"})
	ids := make(chan string, 8)
	for range cap(ids) {
		go func() {
			v, err := s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "home", Action: "create", Name: " CAFE\u0301   СЕМЕЙНОЕ "})
			if err != nil {
				t.Error(err)
			}
			ids <- v.ID
		}()
	}
	for range cap(ids) {
		if got := <-ids; got != first.ID {
			t.Fatalf("duplicate context %q", got)
		}
	}
	other := edit(model.ContextWrite{Action: "create", Name: first.Name, SpaceID: "work"})
	if first.ID == other.ID {
		t.Fatal("space collision")
	}
	second := edit(model.ContextWrite{Action: "create", Name: "Семейное меню"})
	partial, err := s.FindOwnerContexts(ctx, owner, model.ContextLookup{SpaceID: "home", Name: "семейное"})
	if err != nil || partial.Exact != nil || len(partial.Candidates) != 2 {
		t.Fatal(partial, err)
	}
	edit(model.ContextWrite{Action: "create", Name: "Игрушки"})
	short, err := s.FindOwnerContexts(ctx, owner, model.ContextLookup{SpaceID: "home", Name: "и бюджет"})
	if err != nil || len(short.Candidates) != 0 {
		t.Fatal(short, err)
	}
	if _, err = s.WriteOwnerContext(ctx, owner, model.ContextWrite{SpaceID: "home", Action: "alias", ID: first.ID, Name: second.Name}); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	renamed := edit(model.ContextWrite{Action: "rename", ID: first.ID, Name: "Лето"})
	if renamed.ID != first.ID || !slices.Contains(renamed.Aliases, first.Name) {
		t.Fatal(renamed)
	}
	edit(model.ContextWrite{Action: "alias", ID: first.ID, Name: "Каникулы"})
	edit(model.ContextWrite{Action: "merge", ID: first.ID, TargetID: second.ID})
	third := edit(model.ContextWrite{Action: "create", Name: "Дом"})
	merged := edit(model.ContextWrite{Action: "merge", ID: second.ID, TargetID: third.ID})
	for _, q := range []model.ContextLookup{{ID: first.ID}, {ID: second.ID}, {Name: first.Name}, {Name: "Каникулы"}, {Name: "лето"}, {Name: second.Name}} {
		q.SpaceID = "home"
		m, err := s.FindOwnerContexts(ctx, owner, q)
		if err != nil || m.Exact == nil || m.Exact.ID != merged.ID {
			t.Fatal(q, m, err)
		}
	}
	foreign := model.Auth{Principal: "guest", Spaces: []string{"work"}, Writable: true}
	_, err = s.FindOwnerContexts(ctx, foreign, model.ContextLookup{SpaceID: "home", ID: first.ID})
	if !errors.Is(err, model.ErrDenied) {
		t.Fatal(err)
	}
	_, err = s.WriteOwnerContext(ctx, foreign, model.ContextWrite{SpaceID: "work", Action: "merge", ID: other.ID, TargetID: first.ID})
	if !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
}
