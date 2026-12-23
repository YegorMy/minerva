package source

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/model"
)

func TestWorkspaceOf(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(repo, "gone")
	for _, tc := range []struct {
		cwd  string
		want *model.Workspace
	}{
		{"", nil},
		{repo, &model.Workspace{CWD: repo, RepoRoot: repo, Repo: "repo"}},
		{plain, &model.Workspace{CWD: plain}},
		{missing, &model.Workspace{CWD: missing}}, // not on this machine: repo unknown
		{"relative/dir", &model.Workspace{CWD: "relative/dir"}},
	} {
		got := WorkspaceOf(tc.cwd)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Fatalf("%q: got %+v want %+v", tc.cwd, got, tc.want)
		}
	}
}
