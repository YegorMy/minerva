package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
)

// Older-schema fixtures synthesized from a current store also remove 019.
func migrationFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func beforeCards(t *testing.T) string {
	return migrationFixture(t, "tags_v36.sql") + migrationFixture(t, "areas_v34.sql") + migrationFixture(t, "cards_v30.sql")
}

func withoutEvidenceReuse(t *testing.T) string {
	return beforeCards(t) + migrationFixture(t, "evidence_reuse_v18.sql")
}

func TestUpgradeVersionOnePreservesCanonicalRows(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, migrations.Initial); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','private','fixture','local','original','retained','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	blobs, err := blobfs.New(filepath.Join(root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, blobs)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
		t.Fatalf("migration version=%d err=%v", version, err)
	}
	var title string
	if err := s.db.QueryRowContext(ctx, "SELECT title FROM conversations WHERE id='conv'").Scan(&title); err != nil || title != "retained" {
		t.Fatalf("lost canonical row: %q %v", title, err)
	}
}

func TestUpgradeVersionTwoAddsContextsAndKeepsData(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "minerva.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations.Ordered[:2] {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('conv','private','fixture','local','original','retained','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		blobs, err := blobfs.New(filepath.Join(root, "blobs"))
		if err != nil {
			t.Fatal(err)
		}
		s, err := Open(ctx, root, blobs)
		if err != nil {
			t.Fatal(err)
		}
		var version, roots, convs int
		var title, leaf string
		if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
			t.Fatalf("version=%d err=%v", version, err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT title,active_leaf_event_id,(SELECT count(*) FROM contexts WHERE kind='root'),(SELECT count(*) FROM contexts WHERE kind='conversation') FROM conversations`).Scan(&title, &leaf, &roots, &convs); err != nil {
			t.Fatal(err)
		}
		if title != "retained" || leaf != "" || roots != 1 || convs != 1 {
			t.Fatalf("round %d: title=%q leaf=%q roots=%d convs=%d", round, title, leaf, roots, convs)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpgrade28ProjectNotes(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	if _, err := f.s.db.ExecContext(ctx, beforeCards(t)+`INSERT INTO owner_contexts(id,space_id,name,description) VALUES('p','s','Project','');
        DROP TABLE project_note_revisions;
        DROP TABLE project_notes;
        DROP TABLE task_source_corrections;
        DROP TABLE task_transitions;
        DROP TABLE conversation_tags;
        PRAGMA user_version=28;`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	var version, count int
	if err := f.s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
		t.Fatal(version, err)
	}
	if err := f.s.db.QueryRowContext(ctx, "SELECT count(*) FROM owner_contexts WHERE id='p' AND name='Project'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if err := f.s.db.QueryRowContext(ctx, "SELECT count(*) FROM project_note_revisions").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestUpgrade30AddsEmptyCardCatalog(t *testing.T) {
	f := newFx(t)
	if _, err := f.s.db.Exec(beforeCards(t) + `INSERT INTO owner_contexts(id,space_id,name,description) VALUES('c','s','Work','');
		INSERT INTO project_notes(id,space_id,context_id,author,head) VALUES('note','s','c','owner',1);
		PRAGMA user_version=30;`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	var version, cards, old, broken int
	err := f.s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT count(*) FROM memory_cards),(SELECT count(*) FROM project_notes WHERE id='note'),
		(SELECT count(*) FROM pragma_foreign_key_check)`).Scan(&version, &cards, &old, &broken)
	if err != nil || version != migrations.Version || cards != 0 || old != 1 || broken != 0 {
		t.Fatal(version, cards, old, broken, err)
	}
}

func TestUpgrade31PreservesUnpinnedNote(t *testing.T) {
	f := bfx(t)
	project, err := f.s.WriteOwnerContext(f.ctx, owner, model.ContextWrite{SpaceID: "a", Action: "create", Name: "Project"})
	if err != nil {
		t.Fatal(err)
	}
	w := bw("", 0, "note", "active", span("a/e1", 0, 6))
	w.Note, w.HomeContexts = &model.NoteDetails{}, []string{project.ID}
	old := mustRemember(t, f, w)
	if _, err = f.s.db.Exec(migrationFixture(t, "tags_v36.sql") + migrationFixture(t, "areas_v34.sql") + `DROP TRIGGER evidence_coordinate_insert; DROP TRIGGER evidence_coordinate_delete;
		DROP TABLE evidence_manifest_buckets; DROP TABLE evidence_coordinates; DROP TABLE memo_pins; PRAGMA user_version=31;`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	replay := mustRemember(t, f, w)
	if !replay.Replayed || replay.Ref != old.Ref {
		t.Fatal(replay)
	}
	req := model.MemoRequest{SpaceID: "a", ContextName: "Project"}
	got, err := f.s.ReadMemo(f.ctx, owner, req)
	if err != nil || got.Context == nil || len(got.Context.Entries) != 0 {
		t.Fatalf("old note in memo: %+v, %v", got, err)
	}
	w.ID, w.ExpectedRevision, w.RequestID, w.Note.Pinned = old.Ref.ID, 1, "pin", true
	pinned := mustRemember(t, f, w)
	f.reopen()
	got, err = f.s.ReadMemo(f.ctx, owner, req)
	if err != nil || got.Context == nil || len(got.Context.Entries) != 1 || got.Context.Entries[0].Ref != pinned.Ref {
		t.Fatalf("pin after reopening: %+v, %v", got, err)
	}
}

func TestUpgrade32OrdersExistingEvidenceSlots(t *testing.T) {
	f := newFx(t)
	if _, err := f.s.db.Exec(migrationFixture(t, "tags_v36.sql") + migrationFixture(t, "areas_v34.sql") + `DROP TRIGGER evidence_coordinate_insert; DROP TRIGGER evidence_coordinate_delete;
		DROP TABLE evidence_manifest_buckets; DROP TABLE evidence_coordinates; PRAGMA user_version=32;`); err != nil {
		t.Fatal(err)
	}
	f.imp("a", "art", map[string][]string{"old": {"one"}})
	p := f.proj()
	doc := f.doc("a", "old", p.ID, "one", 1, "one")
	var slots []model.GenerationManifest
	for i := 0; i < 2; i++ {
		g := f.begin("a", model.GenerationLexical, p.ID, "")
		if err := f.s.PutDocuments(f.ctx, owner, "a", g.ID, []model.IndexDocument{doc}); err != nil {
			t.Fatal(err)
		}
		slots = append(slots, g)
	}
	f.reopen()
	for _, g := range slots {
		var ids []string
		err := walkEvidenceDescriptors(f.ctx, f.s.db, g, func(d model.IndexDocument) error {
			ids = append(ids, d.ID)
			return nil
		})
		if err != nil || len(ids) != 1 || ids[0] != doc.ID {
			t.Fatalf("migrated slot %s: ids %v, err %v", g.ID, ids, err)
		}
	}
	if err := f.s.DeleteGeneration(f.ctx, owner, "a", slots[0].ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM evidence_coordinates WHERE slot=?", slots[1].ID); n != 1 {
		t.Fatalf("surviving slot has %d coordinates", n)
	}
	if n := count(t, f.s, "SELECT count(*) FROM evidence_coordinates"); n != 1 {
		t.Fatalf("generation cleanup left %d coordinates", n)
	}
}
