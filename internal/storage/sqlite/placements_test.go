package sqlite

import (
	"errors"
	"reflect"
	"testing"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
)

func TestPlacementMigrationAndReplay(t *testing.T) {
	f := areas(t)
	a, b := f.area("old"), f.area("new")
	// Construct a 035 store with an existing content revision but no placement history.
	if _, err := f.s.db.Exec(migrationFixture(t, "tags_v36.sql") + "DROP TABLE item_move_receipts; DROP TABLE item_placements; PRAGMA user_version=35;"); err != nil {
		t.Fatal(err)
	}
	const note = "pnote_old"
	if _, err := f.s.db.Exec(`INSERT INTO project_notes(id,space_id,context_id,author,head) VALUES(?,'a',?,'agent:original',1)`, note, a); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`INSERT INTO project_note_revisions VALUES(?,1,'agent:original','session','legacy','digest','published','topic','title','text','[]','2026-01-01T00:00:00Z')`, note); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	list := func(home string) []model.AreaItem {
		t.Helper()
		r, err := f.s.AreaTree(f.ctx, owner, model.AreaTreeRequest{SpaceID: "a", AreaID: home, View: "items"})
		if err != nil {
			t.Fatal(err)
		}
		return r.Items
	}
	legacy := list(a)
	if count(t, f.s, "PRAGMA user_version") != migrations.Version || len(legacy) != 1 || legacy[0].Placement != (model.AreaPlacement{AreaID: a}) {
		t.Fatal(legacy)
	}
	r := model.AreaMove{SpaceID: "a", Kind: "project_note", ID: note, ToAreaID: b, RequestID: "relocate", Source: &model.TaskSourceChoice{Kind: "self"}, ExpectedPlacementVersion: new(int64(0))}
	// Failure after updating membership and writing history must roll both back.
	if _, err := f.s.db.Exec("CREATE TRIGGER fail_move BEFORE INSERT ON item_move_receipts BEGIN SELECT RAISE(ABORT,'interrupted receipt'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MoveAreaItem(f.ctx, owner, r); err == nil || !reflect.DeepEqual(legacy, list(a)) || len(list(b)) != 0 || count(t, f.s, "SELECT count(*) FROM item_placements") != 0 {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("DROP TRIGGER fail_move"); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.MoveAreaItem(f.ctx, owner, r)
	if err != nil || got.Version != 1 || got.FromAreaID != a || got.ToAreaID != b {
		t.Fatal(got, err)
	}
	f.reopen()
	replay, err := f.s.MoveAreaItem(f.ctx, owner, r)
	if err != nil || !reflect.DeepEqual(got, replay) || len(list(a)) != 0 || list(b)[0].Placement.FromAreaID != a || list(b)[0].Placement.Action != "moved" || count(t, f.s, "SELECT count(*) FROM pragma_foreign_key_check") != 0 || count(t, f.s, "SELECT count(*) FROM item_placements") != 1 {
		t.Fatal(replay, err)
	}
	r.RequestID = "stale"
	var clash *model.PlacementConflict
	if _, err = f.s.MoveAreaItem(f.ctx, owner, r); !errors.As(err, &clash) || clash.AreaID != b || clash.Version != 1 {
		t.Fatal(err)
	}
}
