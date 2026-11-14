package answer_test

import (
	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/g3/answer"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestSolCloneCannotDispatch(t *testing.T) {
	f := newFx(t, fxOpts{ledger: filepath.Join(t.TempDir(), "ledger.jsonl")})
	f.seal(t)
	clone := t.TempDir()
	err := filepath.WalkDir(f.dir, func(path string, de fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, _ := filepath.Rel(f.dir, path)
		dst := filepath.Join(clone, rel)
		if de.IsDir() {
			return os.MkdirAll(dst, 0700)
		}
		b, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		return os.WriteFile(dst, b, 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	b := newFake(f.profile)
	rep, err := answer.Run(context.Background(), clone, b, f.opts())
	if err == nil || b.callCount() != 0 {
		t.Errorf("copied execution DB dispatched: err=%v calls=%d accepted=%d", err, b.callCount(), rep.Accepted)
	}
}
func TestSolMeteredSealNeedsAllocation(t *testing.T) {
	f := newFx(t, fxOpts{noLedger: true})
	_, err := answer.Seal(context.Background(), f.dir, f.in)
	if err == nil {
		t.Error("metered plan sealed without aggregate allocation")
	}
}
func TestSolDenominatorMustMatchQuestions(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.in.Suite.Denominator++
	p, _, err := answer.Prepare(f.dir, f.in)
	if ident.CodeOf(err) != ident.CodeDenominator {
		t.Errorf("declared denominator %d but %d questions: planned %d tasks err=%v", f.in.Suite.Denominator, len(f.qs), len(p.Tasks), err)
	}
}
