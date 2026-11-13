package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpAndDispatchHaveNoSideEffects(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	paths := []string{
		"", "owner", "owner probe", "owner plan", "owner ingest", "owner funding", "owner hivedocs", "eval",
		"e1", "e1 export-json", "e1 export-minerva", "e1 extract", "e1 summary",
		"e1 eval-inspect", "e1 eval-prepare", "e1 eval-answer", "e1 eval-blind", "e1 eval-score",
		"g3", "g3 index", "g3 retrieve", "g3 preflight", "g3 plan",
		"g3 answer", "g3 answer plan", "g3 answer seal", "g3 answer run", "g3 answer resume", "g3 answer status",
		"g3 judge", "g3 judge export-blind", "g3 judge run", "g3 judge resume", "g3 judge status", "g3 judge synthetic",
		"g3 o2", "g3 o2 export", "g3 calibrate", "g3 compare", "g3 report",
		"g3 price-table", "g3 price-table anthropic", "g3 scope", "g3 scope check",
		"lme", "lme audit", "lme select", "lme import", "lme dev",
		"lme pilot-manifest", "lme pilot-validate", "lme dev-check", "lme pilot-run", "lme pilot-report",
		"lme judge-v2", "lme judge-v2 snapshot", "lme judge-v2 preflight", "lme judge-v2 run", "lme judge-v2 report",
	}
	for _, form := range paths {
		path := strings.Fields(form)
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
