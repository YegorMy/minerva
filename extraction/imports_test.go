package extraction

import (
	"crypto/sha256"
	"encoding/hex"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func importsOf(t *testing.T, dir string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			out[path] = append(out[path], p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestImportGraph(t *testing.T) {
	const exp = "github.com/YegorMy/minerva/experiments"
	const ext = "github.com/YegorMy/minerva/extraction"
	for _, c := range []struct {
		dir       string
		forbidden []string
	}{
		{".", []string{exp, "github.com/YegorMy/minerva/storage", "github.com/YegorMy/minerva/internal"}},      // extraction: model and runner only
		{"../model", []string{exp, ext, "github.com/YegorMy/minerva/storage"}},                                 // model imports runner at most
		{"../storage", []string{exp, ext}},                                                                     // storage must not import extraction
		{"../runner", []string{"github.com/YegorMy/minerva/model", ext, "github.com/YegorMy/minerva/storage"}}, // runner stays independent
	} {
		for file, imps := range importsOf(t, c.dir) {
			for _, im := range imps {
				for _, bad := range c.forbidden {
					if im == bad || strings.HasPrefix(im, bad+"/") {
						t.Errorf("%s imports %s", file, im)
					}
				}
			}
		}
	}
}

// The schema is part of ConfigID (SchemaSHA256 = sha256 of the runner canonical form).
func TestSchemaDigestPinned(t *testing.T) {
	s, err := CompileOutputSchema()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(s.Canonical())
	if got := hex.EncodeToString(sum[:]); got != "11ad92e06b11f16114372d8df88945d04f27f678946a4e2675f303b89050ef56" {
		t.Fatalf("output schema digest moved: %s (a new schema is a new ConfigID)", got)
	}
}
