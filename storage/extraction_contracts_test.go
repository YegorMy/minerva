package storage_test

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/internal/storage/sqlite"
	"github.com/YegorMy/minerva/storage"
)

var (
	_ storage.SourceManifestReader = (*sqlite.Store)(nil)
	_ storage.JobsStore            = (*sqlite.Store)(nil)
)

// storage speaks model types only: no extraction, no experiments, no runner (test 46).
func TestStorageImportGraph(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(err)
	}
	for _, f := range files {
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if strings.HasPrefix(p, "github.com/YegorMy/minerva/extraction") || strings.Contains(p, "/experiments") {
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
}
