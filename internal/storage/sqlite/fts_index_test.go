package sqlite

import "testing"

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
