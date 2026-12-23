package minerva_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestProductDoesNotImportLaboratory(t *testing.T) {
	for _, target := range []string{".", "./cmd/minerva"} {
		out, err := exec.Command("go", "list", "-mod=readonly", "-deps", target).CombinedOutput()
		if err != nil {
			t.Fatalf("%s dependencies: %v\n%s", target, err, out)
		}
		for _, dep := range strings.Fields(string(out)) {
			if strings.HasPrefix(dep, "github.com/YegorMy/minerva/experiments/") || dep == "github.com/YegorMy/minerva/eval" {
				t.Errorf("product %s depends on laboratory package %s", target, dep)
			}
		}
	}
}
