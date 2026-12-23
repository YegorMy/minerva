package sqlite

import (
	"testing"

	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

func ftsRows(t *testing.T, f *fx, eventID string) int {
	t.Helper()
	return count(t, f.s, "SELECT count(*) FROM event_fts WHERE event_id=?", eventID)
}

func ftsMatch(t *testing.T, f *fx, word string) int {
	t.Helper()
	return count(t, f.s, "SELECT count(*) FROM event_fts WHERE event_fts MATCH ?", word)
}

func TestFTSNewEventsIndexedOnce(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"alpha"}, "e2": {"beta"}})
	for _, id := range []string{"a/e1", "a/e2"} {
		if n := ftsRows(t, f, id); n != 1 {
			t.Fatalf("%s: %d fts rows", id, n)
		}
	}
	if ftsMatch(t, f, "alpha") != 1 {
		t.Fatal("alpha not searchable once")
	}
}

func TestFTSRevisedEventReplacesRow(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"oldtext"}, "e2": {"stable"}})
	r := f.imp("a", "art1", map[string][]string{"e1": {"newtext"}})
	if r.Revised != 1 {
		t.Fatalf("want 1 revised, got %+v", r)
	}
	if ftsRows(t, f, "a/e1") != 1 || ftsRows(t, f, "a/e2") != 1 {
		t.Fatal("want exactly one row per event")
	}
	if ftsMatch(t, f, "oldtext") != 0 || ftsMatch(t, f, "newtext") != 1 {
		t.Fatal("stale or missing text")
	}
}

func TestFTSReimportUnchangedKeepsOneRow(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"alpha"}})
	r := f.imp("a", "art1", map[string][]string{"e1": {"alpha"}})
	if r.Unchanged != 1 {
		t.Fatalf("want unchanged, got %+v", r)
	}
	if n := ftsRows(t, f, "a/e1"); n != 1 {
		t.Fatalf("%d fts rows after reimport", n)
	}
}

func TestFTSRawRevisionPreservesIndexedRow(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"alpha"}})
	// A later row makes DELETE + INSERT observable even when the text is identical.
	f.imp("a", "art2", map[string][]string{"later": {"beta"}})
	row := count(t, f.s, "SELECT rowid FROM event_fts WHERE event_id='a/e1'")
	run, err := f.s.BeginImport(f.ctx, owner, "a", "fix", "o", "rewrite", nil)
	if err != nil {
		t.Fatal(err)
	}
	e := model.Event{ID: "a/e1", ConversationID: "conv-a", ExternalID: "e1", Role: "user", Kind: "message",
		ArtifactID: "art2", Locator: "l:e1", Ordinal: 1, Raw: []byte(`{"ordinal":1}`),
		Parts: []model.Part{{Kind: "text", Text: "alpha"}}}
	r, err := f.s.CommitBatch(f.ctx, owner, run, "a", app.Batch{Events: []model.Event{e}})
	if err != nil || r.Revised != 1 {
		t.Fatalf("metadata revision: receipt %+v, error %v", r, err)
	}
	if got := count(t, f.s, "SELECT current_revision FROM events WHERE id='a/e1'"); got != 2 {
		t.Fatalf("current revision %d, want 2", got)
	}
	if got := count(t, f.s, "SELECT count(*) FROM occurrences WHERE event_id='a/e1' AND revision=2 AND artifact_id='art2'"); got != 1 {
		t.Fatalf("got %d new occurrences, want 1", got)
	}
	if got := count(t, f.s, "SELECT rowid FROM event_fts WHERE event_id='a/e1'"); got != row || ftsMatch(t, f, "alpha") != 1 {
		t.Fatal("metadata-only revision rewrote the indexed row or lost its match")
	}
}

func TestFTSRevisionCrossesEmptyText(t *testing.T) {
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {"alpha"}})
	f.imp("a", "art1", map[string][]string{"e1": {"  "}})
	if ftsRows(t, f, "a/e1") != 0 || ftsMatch(t, f, "alpha") != 0 {
		t.Fatal("blank revision retained indexed text")
	}
	f.imp("a", "art1", map[string][]string{"e1": {"beta"}})
	if ftsRows(t, f, "a/e1") != 1 || ftsMatch(t, f, "beta") != 1 {
		t.Fatal("first searchable text after a blank revision was not indexed")
	}
}
