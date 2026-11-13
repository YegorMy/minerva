package hivedocs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitRun(t *testing.T, dir, date string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=synthetic", "-c", "user.email=synthetic@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	c.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z") // author date must never be used
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func chtimes(t *testing.T, p, ts string) {
	t.Helper()
	m, _ := time.Parse(time.RFC3339, ts)
	if err := os.Chtimes(p, m, m); err != nil {
		t.Fatal(err)
	}
}

// Synthetic repo, truthful dates (all within the days of writing). Document bytes v1 are committed
// at 2026-11-10, replaced by v2 at 2026-11-11 and restored to v1 at 2026-11-12: the git candidate
// is the committer date of the EARLIEST commit holding exactly these bytes. A changed file whose
// bytes are in no commit gets no git candidate; the earliest candidate wins.
func TestNotAfterGitExactBlobAndMin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	proj := t.TempDir()
	ws := filepath.Join(proj, ".hive-workspace")
	doc := filepath.Join(ws, "notes", "A.md")
	early := filepath.Join(ws, "notes", "B.md")
	changed := filepath.Join(ws, "notes", "C.md")
	gitRun(t, proj, "2026-11-10T09:00:00Z", "init", "-q")
	write(t, doc, "# synthetic v1\n")
	write(t, early, "# synthetic early file\n")
	write(t, changed, "# synthetic committed text\n")
	gitRun(t, proj, "2026-11-10T09:00:00Z", "add", ".")
	gitRun(t, proj, "2026-11-10T10:00:00Z", "commit", "-q", "-m", "v1")
	write(t, doc, "# synthetic v2\n")
	gitRun(t, proj, "2026-11-11T10:00:00Z", "commit", "-q", "-am", "v2")
	write(t, doc, "# synthetic v1\n")
	gitRun(t, proj, "2026-11-12T10:00:00Z", "commit", "-q", "-am", "v1 again")
	write(t, changed, "# synthetic edited after the commit\n") // bytes in no commit
	chtimes(t, doc, "2026-11-12T18:00:00Z")                    // later than the commit: git wins
	chtimes(t, early, "2026-11-09T08:00:00Z")                  // earlier than the commit: mtime wins
	chtimes(t, changed, "2026-11-12T19:00:00Z")
	rootsFile := filepath.Join(t.TempDir(), "roots.txt")
	write(t, rootsFile, ws+"\n")
	roots, err := readRoots(rootsFile)
	if err != nil {
		t.Fatal(err)
	}
	docs, sum, err := collect(roots, nil, map[string]writeEntry{})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*docInfo{}
	for _, d := range docs {
		by[filepath.Base(d.Abs)] = d
	}
	a := by["A.md"]
	if a.DateSource != "not_after_git_commit" || a.Chosen.At != "2026-11-10T10:00:00Z" || len(a.Cands) != 2 || a.Occurred != nil || a.Chosen.Blob == "" || a.Chosen.Commit == "" {
		t.Fatalf("A: %+v chosen=%+v cands=%+v", a, a.Chosen, a.Cands)
	}
	b := by["B.md"]
	if b.DateSource != "not_after_file_mtime" || b.Chosen.At != "2026-11-09T08:00:00Z" || len(b.Cands) != 2 {
		t.Fatalf("B: %+v cands=%+v", b, b.Cands)
	}
	c := by["C.md"]
	if c.DateSource != "not_after_file_mtime" || len(c.Cands) != 1 || c.Cands[0].Source != "file_mtime" {
		t.Fatalf("changed file must have no git candidate: %+v cands=%+v", c, c.Cands)
	}
	if got := sum.Total.DateSources; got["not_after_git_commit"] != 1 || got["not_after_file_mtime"] != 2 {
		t.Fatalf("date sources: %v", got)
	}
}

// The order is write event, frontmatter day, bound; a bound never wins over an exact or day time.
func TestAssignDateOrderAndNone(t *testing.T) {
	mt := time.Date(2026, 11, 12, 20, 0, 0, 0, time.UTC)
	g := newGitLookup()
	d := &docInfo{Abs: "/x/y.md", Root: "/x", SHA: strings.Repeat("a", 64), FM: map[string]string{"created": "2026-11-05"}, Mtime: mt}
	assignDate(d, nil, map[string]writeEntry{}, g)
	if d.DateSource != "frontmatter_day" || d.Day != "2026-11-05" || d.Chosen != nil {
		t.Fatalf("day before bound: %+v", d)
	}
	d = &docInfo{Abs: "/x/y.md", Root: "/x", SHA: strings.Repeat("a", 64), Mtime: mt}
	assignDate(d, nil, map[string]writeEntry{"/x/y.md": {FirstWrite: "2026-11-01T00:00:00Z", WriteSHAs: map[string]string{strings.Repeat("a", 64): "2026-11-06T07:00:00Z"}}}, g)
	if d.DateSource != "write_event_exact" || d.Chosen != nil {
		t.Fatalf("write event first: %+v", d)
	}
	d = &docInfo{Abs: "/x/y.md", Root: "/x", SHA: strings.Repeat("a", 64)}
	assignDate(d, nil, map[string]writeEntry{}, g)
	if d.DateSource != "none" || d.NoneReason != "no_time_source" || d.Occurred != nil {
		t.Fatalf("none: %+v", d)
	}
}
