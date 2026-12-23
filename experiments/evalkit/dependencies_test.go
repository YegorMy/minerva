package evalkit_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The base must remain usable below both G3 and the independently owned Arm layer.
// This guards production imports; cross-path compatibility tests intentionally
// import the old G3 facades and are exempt through the _test.go exclusion below.
func TestBaseDependencyDirection(t *testing.T) {
	for _, pkg := range []string{"ident", "rundb", "attempt"} {
		err := filepath.WalkDir(pkg, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				name, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				for _, forbidden := range []string{"github.com/YegorMy/minerva/experiments/g3/", "github.com/YegorMy/minerva/experiments/evalkit/arm", "github.com/YegorMy/minerva/runner/config", "github.com/YegorMy/minerva/runner/anthropic", "github.com/YegorMy/minerva/runner/openaicompat", "github.com/YegorMy/minerva/runner/cli"} {
					if strings.HasPrefix(name, forbidden) {
						t.Errorf("%s imports higher layer %s", path, name)
					}
				}
				if pkg == "ident" && strings.HasPrefix(name, "github.com/YegorMy/minerva/experiments/evalkit/") {
					t.Errorf("ident imports another base layer: %s", name)
				}
				if pkg == "rundb" && strings.HasPrefix(name, "github.com/YegorMy/minerva/experiments/evalkit/attempt") {
					t.Errorf("rundb imports attempt: %s", name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
