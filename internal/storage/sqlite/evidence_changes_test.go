package sqlite

import (
	"errors"
	"github.com/YegorMy/minerva/model"
	"testing"
)

func TestEvidenceJournalTracksCanonicalEditsAcrossRestart(t *testing.T) {
	f := newFx(t)
	f.imp("a", "before", map[string][]string{"one": {"first transcript"}})
	p := f.proj()
	g := f.begin("a", model.GenerationLexical, p.ID, "")
	if err := f.s.PublishGeneration(f.ctx, owner, "a", g.ID, "", seal(0, 0)); err != nil {
		t.Fatal(err)
	}
	head := func(space string) int64 {
		t.Helper()
		out, err := changeHead(f.ctx, f.s.db, space)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := head("a")
	if a == 0 {
		t.Fatal("import was not journaled")
	}
	c, k := f.wm()
	for _, q := range []string{
		"UPDATE event_revisions SET body=replace(body,'first transcript','new transcript') WHERE event_id='a/one'",
		"UPDATE conversations SET deleted=1 WHERE id='conv-a'",
		"UPDATE conversations SET deleted=0 WHERE id='conv-a'",
		"INSERT INTO tombstones(kind,id,space_id) VALUES('event','a/one','a')",
		"UPDATE tombstones SET kind='artifact' WHERE id='a/one'",
		"UPDATE tombstones SET kind='event' WHERE id='a/one'",
		"DELETE FROM tombstones WHERE kind='event' AND id='a/one'",
	} {
		if _, err := f.s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
		next := head("a")
		if next <= a || head("b") != 0 {
			t.Fatalf("missed or cross-space change: %s", q)
		}
		a = next
	}
	if c2, k2 := f.wm(); c2 != c || k2 != k {
		t.Fatal("fixture bumped global watermarks")
	}
	if _, current, err := f.s.ActiveEvidenceBase(f.ctx, owner, "a", model.GenerationLexical); err != nil || current {
		t.Fatal("stale receipt after raw canonical edit", err)
	}
	f.reopen()
	if head("a") != a {
		t.Fatal("lost durable checkpoint")
	}
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE events SET deleted=1 WHERE id='a/one'"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if head("a") != a {
		t.Fatal("uncommitted changes visible")
	}
	previous := g.ID
	g = f.begin("a", model.GenerationLexical, p.ID, "")
	if _, err = f.s.db.Exec("UPDATE conversations SET deleted=1 WHERE id='conv-a'"); err != nil {
		t.Fatal(err)
	}
	if err = f.s.PublishGeneration(f.ctx, owner, "a", g.ID, previous, seal(0, 0)); !errors.Is(err, model.ErrConflict) {
		t.Fatal("published mixed journal range", err)
	}
}
