package hivedocs

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const maxGitLog = 20000 // bytes of `git log` output read per file

// gitLookup finds, per root, the git repository around it (git rev-parse from the root's parent
// dir) and answers one question: when was this exact blob first committed at this path?
type gitLookup struct{ tops map[string]string } // root -> repo toplevel ("" = not in a repo)

func newGitLookup() *gitLookup { return &gitLookup{tops: map[string]string{}} }

func git(dir string, stdin []byte, args ...string) (string, bool) {
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err == nil
}

func (g *gitLookup) top(root string) string {
	t, ok := g.tops[root]
	if !ok {
		t, _ = git(filepath.Dir(root), nil, "rev-parse", "--show-toplevel")
		g.tops[root] = t
	}
	return t
}

// exactBlob returns the committer date of the EARLIEST commit that holds exactly data at the
// document's path, with the commit and blob shas. ok is false when the root is not in a repo, the
// path was never committed, or the current bytes were never committed (a changed file).
func (g *gitLookup) exactBlob(d *docInfo, data []byte) (cand timeCandidate, ok bool) {
	top := g.top(d.Root)
	abs, _ := filepath.EvalSymlinks(d.Abs)
	rel, err := filepath.Rel(top, abs)
	if top == "" || err != nil || strings.HasPrefix(rel, "..") {
		return cand, false
	}
	blob, ok := git(top, data, "hash-object", "--no-filters", "--stdin")
	if !ok || blob == "" {
		return cand, false
	}
	// commit lines: "C\t<sha>\t<committer date>"; raw lines: ":<mode> <mode> <old> <new> <status>\t<path>"
	log, ok := git(top, nil, "log", "--no-renames", "--raw", "--no-abbrev", "--format=C%x09%H%x09%cI", "--", rel)
	if !ok {
		return cand, false
	}
	if len(log) > maxGitLog {
		log = log[:maxGitLog]
	}
	var commit string
	var at time.Time
	for _, l := range strings.Split(log, "\n") {
		if f := strings.Split(l, "\t"); len(f) == 3 && f[0] == "C" {
			t, err := time.Parse(time.RFC3339, f[2])
			if err != nil {
				commit = ""
				continue
			}
			commit, at = f[1], t.UTC()
			continue
		}
		if f := strings.Fields(l); commit != "" && len(f) >= 5 && strings.HasPrefix(f[0], ":") && f[3] == blob {
			if cand.Commit == "" || at.Before(mustTime(cand.At)) {
				cand = timeCandidate{Source: "git_commit", At: at.Format(time.RFC3339Nano), Commit: commit, Blob: blob}
			}
		}
	}
	return cand, cand.Commit != ""
}

func mustTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}
