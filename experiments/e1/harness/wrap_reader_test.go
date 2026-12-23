package harness

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/YegorMy/minerva/experiments/e1/extract"
)

func TestReadArmInputWrapRecomputesIdentity(t *testing.T) {
	o := readerFixture(t)
	wrap := func(w []byte) []byte { return append([]byte("<frame>\n"), w...) }
	o.RunDir = filepath.Join(filepath.Dir(o.RunDir), "wrapped-run")
	if _, err := extract.Run(context.Background(), extract.Options{ExportDir: o.ExportDir, RunDir: o.RunDir, FreezePath: o.FreezePath,
		Arm: "A", Backend: readerBackend{}, Concurrency: 1, InputWrap: wrap, WrapperID: "test-wrap/1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadArm(o); err == nil {
		t.Fatal("a wrapped run was read without its wrapper")
	}
	o.InputWrap = wrap
	c, err := ReadArm(o)
	if err != nil {
		t.Fatal(err)
	}
	if units, err := c.Select([]string{"c1", "c2"}, "r0"); err != nil || len(units) != 3 {
		t.Fatalf("units=%d err=%v", len(units), err)
	}
}
