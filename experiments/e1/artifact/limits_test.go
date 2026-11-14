package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func fileSize(t *testing.T, p string) int64 {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func TestBundleLimitsBoundaryAndPlusOne(t *testing.T) {
	dir, s, f := okBundle(t)
	s = withSchema(s)
	out := fileSize(t, filepath.Join(dir, f.Result.OutputRef))
	rec := fileSize(t, filepath.Join(dir, f.Result.RecordsRef))
	prov := fileSize(t, filepath.Join(dir, f.Result.ProvenanceRef))
	exact := Limits{OutputBytes: out, RecordsBytes: rec, ProvenanceBytes: prov}
	if _, err := LoadAttemptBundleWithLimits(dir, s, f, exact); err != nil {
		t.Fatalf("exact limits rejected: %v", err)
	}
	for name, lim := range map[string]Limits{
		"output":     {OutputBytes: out - 1, RecordsBytes: rec, ProvenanceBytes: prov},
		"records":    {OutputBytes: out, RecordsBytes: rec - 1, ProvenanceBytes: prov},
		"provenance": {OutputBytes: out, RecordsBytes: rec, ProvenanceBytes: prov - 1},
	} {
		_, err := LoadAttemptBundleWithLimits(dir, s, f, lim)
		if !errors.Is(err, ErrTooLarge) || !errors.Is(err, ErrFormat) {
			t.Errorf("%s limit-1: %v", name, err)
		}
	}
	// defaults delegate to the same function
	if _, err := LoadAttemptBundle(dir, s, f); err != nil {
		t.Fatal(err)
	}
	// the limit is enforced before parsing: an oversize file with garbage content is a size error
	os.WriteFile(filepath.Join(dir, f.Result.RecordsRef), make([]byte, 100), 0o600)
	if _, err := LoadAttemptBundleWithLimits(dir, s, f, Limits{OutputBytes: out, RecordsBytes: 99, ProvenanceBytes: prov}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("%v", err)
	}
}

func TestLoadAcceptedWithLimits(t *testing.T) {
	dir := t.TempDir()
	task := sha("a")
	j := archiveJournal(t, dir)
	j.AppendStarted(started(task, "a1"))
	ok := writeBundle(t, dir, task, "a1", 1)
	j.AppendFinished(ok)
	j.Close()
	st, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := fileSize(t, filepath.Join(dir, ok.Result.RecordsRef))
	if _, err := st.LoadAcceptedWithLimits(dir, task, Limits{OutputBytes: 1 << 20, RecordsBytes: rec, ProvenanceBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LoadAcceptedWithLimits(dir, task, Limits{OutputBytes: 1 << 20, RecordsBytes: rec - 1, ProvenanceBytes: 1 << 20}); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
}

func TestReadJournalWithLimitBoundary(t *testing.T) {
	dir := t.TempDir()
	j := archiveJournal(t, dir)
	j.AppendStarted(started(sha("a"), "a1"))
	j.Close()
	n := fileSize(t, filepath.Join(dir, JournalName))
	if st, err := ReadJournalWithLimit(dir, n); err != nil || len(st.Order) != 1 {
		t.Fatalf("exact limit: %v", err)
	}
	if _, err := ReadJournalWithLimit(dir, n-1); !errors.Is(err, ErrTooLarge) || !errors.Is(err, ErrFormat) {
		t.Fatalf("limit-1: %v", err)
	}
	if _, err := ReadJournal(dir); err != nil { // default unchanged
		t.Fatal(err)
	}
	// a missing journal is still an empty state under a custom limit
	if st, err := ReadJournalWithLimit(t.TempDir(), 10); err != nil || len(st.Order) != 0 {
		t.Fatal(err)
	}
}

func TestReadInsideLimitIsCheckedBeforeReading(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "x"), make([]byte, 1000), 0o600)
	if _, err := ReadInside(dir, "x", 999); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if b, err := ReadInside(dir, "x", 1000); err != nil || len(b) != 1000 {
		t.Fatal(err)
	}
}
