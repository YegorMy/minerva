package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestHelpAndDispatchHaveNoSideEffects(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, path := range [][]string{nil, {"owner"}, {"owner", "probe"}} {
		for _, h := range []string{"--help", "-h"} {
			var out, errOut bytes.Buffer
			args := append(append([]string{}, path...), h)
			if code := RunCLI(args, &out, &errOut); code != 0 || out.Len() == 0 || errOut.Len() != 0 {
				t.Fatalf("%v code=%d stderr=%q", args, code, errOut.String())
			}
		}
	}
	for _, args := range [][]string{{"missing"}, {"owner", "missing"}, {"--help", "--invalid"}} {
		var out, errOut bytes.Buffer
		if code := RunCLI(args, &out, &errOut); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("%v code=%d", args, code)
		}
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 0 {
		t.Fatal("help/dispatch wrote files", entries, e)
	}
	var out, errOut bytes.Buffer
	if code := RunCLI([]string{"owner", "probe", "--workspace", filepath.Join(dir, "never"), "--invalid"}, &out, &errOut); code != 1 {
		t.Fatalf("leaf exit code changed: %d", code)
	}
}
