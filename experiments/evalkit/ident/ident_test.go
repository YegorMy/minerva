package ident_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

func TestReadBoundedRefusesEscapeSymlinkAndOversize(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o600)
	outside := filepath.Join(t.TempDir(), "o.txt")
	os.WriteFile(outside, []byte("x"), 0o600)
	os.Symlink(outside, filepath.Join(root, "link.txt"))
	if b, err := ident.ReadBounded(root, "a.txt", 10); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	for rel, want := range map[string]ident.Code{"../x": ident.CodePathEscape, "/etc/passwd": ident.CodePathEscape, "link.txt": ident.CodePathEscape, "missing": ident.CodeUnreadable} {
		if _, err := ident.ReadBounded(root, rel, 10); ident.CodeOf(err) != want {
			t.Errorf("%s: %v", rel, err)
		}
	}
	if _, err := ident.ReadBounded(root, "a.txt", 2); ident.CodeOf(err) != ident.CodeOversize {
		t.Fatal("oversize accepted")
	}
}

func TestHashAndStrictJSON(t *testing.T) {
	a, _ := ident.HashArray("d", "ab", "c")
	b, _ := ident.HashArray("d", "a", "bc")
	if a == b || !a.Valid() {
		t.Fatal("hash array is not length-safe")
	}
	var v struct{ A string }
	if ident.DecodeJSON([]byte(`{"A":"1","A":"2"}`), &v) == nil || ident.DecodeJSON([]byte(`{"A":"1"} x`), &v) == nil {
		t.Fatal("duplicate keys or trailing data accepted")
	}
	if err := ident.DecodeJSON([]byte(`{"A":"1","B":2}`), &v); err != nil || v.A != "1" {
		t.Fatal(err)
	}
	if strings.Contains((&ident.Error{Code: ident.CodeStrictJSON, Where: "f"}).Error(), "{") {
		t.Fatal("error text")
	}
}
