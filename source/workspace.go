package source

import (
	"os"
	"path/filepath"

	"github.com/YegorMy/minerva/model"
)

// WorkspaceOf describes an agent session working directory. The repository is the
// nearest ancestor holding a .git entry, found only if the directory exists on
// this machine now; otherwise only the cwd is recorded.
func WorkspaceOf(cwd string) *model.Workspace {
	if cwd == "" {
		return nil
	}
	w := &model.Workspace{CWD: cwd}
	if !filepath.IsAbs(cwd) {
		return w
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return w
	}
	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			w.RepoRoot, w.Repo = dir, filepath.Base(dir)
			if rel, err := filepath.Rel(dir, filepath.Clean(cwd)); err == nil && rel != "." {
				w.RelPath = filepath.ToSlash(rel)
			}
			return w
		}
		if filepath.Dir(dir) == dir {
			return w
		}
	}
}
