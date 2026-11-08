package artifact

import (
	"os"
	"path/filepath"
	"testing"
)

// symlinkOf moves dir/name to a sibling location and leaves a symlink to it in its place.
func symlinkOf(t *testing.T, dir, name string) {
	t.Helper()
	real := filepath.Join(t.TempDir(), name)
	if err := os.Rename(filepath.Join(dir, name), real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func TestNoFollowJournalAndRun(t *testing.T) {
	dir := t.TempDir()
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	j.AppendStarted(started(sha("a"), "a1"))
	j.Close()
	if err := WriteRun(dir, RunFile{Schema: RunSchema, RunID: "r", FreezeSHA256: sha("f"), ExportManifestSHA256: sha("e"),
		Schedule: []ScheduleEntry{{"s", "A", []string{"r0"}}}}); err != nil {
		t.Fatal(err)
	}
	symlinkOf(t, dir, JournalName)
	symlinkOf(t, dir, RunName)
	if _, err := ReadJournal(dir); err == nil {
		t.Fatal("symlinked journal read")
	}
	if _, err := OpenJournal(dir); err == nil {
		t.Fatal("symlinked journal opened for append")
	}
	if _, err := ReadRun(dir); err == nil {
		t.Fatal("symlinked RUN.json read")
	}
	if !RunExists(dir) {
		t.Fatal("a symlinked RUN.json must count as present (and then be refused), not as absent")
	}
}

func TestNoFollowManifestAndParents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ex")
	if _, err := WriteExport(dir, testBuild()); err != nil {
		t.Fatal(err)
	}
	symlinkOf(t, dir, ManifestName)
	if _, err := ReadExport(dir); err == nil {
		t.Fatal("symlinked manifest read")
	}
	// symlinked parent component of an attempt file
	rd := t.TempDir()
	f := writeBundle(t, rd, sha("a"), "a1", 1)
	symlinkOf(t, filepath.Join(rd, "attempts"), "a1")
	if _, err := LoadAttemptBundle(rd, withSchema(started(sha("a"), "a1")), withFin(f)); err == nil {
		t.Fatal("symlinked attempt directory followed")
	}
}

func withFin(f AttemptFinished) AttemptFinished {
	f.Schema, f.Type = JournalSchema, TypeAttemptFinished
	return f
}

func TestNoFollowLedgerAndHelpers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ledger.jsonl")
	l := OpenLedger(p)
	if _, err := l.Totals(); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(t.TempDir(), "real.jsonl")
	os.Rename(p, real)
	os.Symlink(real, p)
	if _, err := l.Totals(); err == nil {
		t.Fatal("symlinked ledger opened")
	}
	if err := l.Reserve(res("x", "w2", "0.1"), MustMoney("1")); err == nil {
		t.Fatal("symlinked ledger reserved")
	}
	if _, err := ReadFileLimited(p, 1<<20); err == nil {
		t.Fatal("ReadFileLimited followed a symlink")
	}
	target := filepath.Join(t.TempDir(), "t")
	os.WriteFile(target, []byte("x"), 0o600)
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(target, link)
	if err := WriteFileSync(link, []byte("y")); err == nil {
		t.Fatal("WriteFileSync wrote through a symlink")
	}
	if b, _ := os.ReadFile(target); string(b) != "x" {
		t.Fatal("target modified")
	}
}
