package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// R2 with a stable off-path denial: the final probe remains denied even though
// the active path has recovered. Comparing only ReadStatus cannot detect this.
func TestSolP22R2OffPathDenialDoesNotMaskRecovery(t *testing.T) {
	f := newSFX(t)
	f.observeOK(pa, "a", "sc")
	f.observeOK(pa, "a", "sc2")
	f.deny("a/n2", "a/x1")
	denied := f.observe(pa, "a", "sc")
	if denied.Status != model.ReadDenied {
		t.Fatal("fixture")
	}
	checks := 0
	f.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation != policy.SourceRead {
			return nil
		}
		if r.ObjectID == "a/x1" {
			return errors.New("synthetic stable off-path denial")
		}
		if r.ObjectID == "a/n2" {
			checks++
			if checks == 2 {
				return errors.New("synthetic transient path denial")
			}
		}
		return nil
	})
	err := f.s.MarkSourceStatus(f.ctx, pa, "a", "sc", denied.Status, denied.Reason, denied.Seq)
	f.deny("a/x1") // stable final policy: entire active path is readable
	if err != nil {
		return // refusal without acknowledging this signal is safe
	}
	m, st, err := f.s.ReadManifest(f.ctx, pa, "a", "sc")
	if err != nil || st != model.ReadOK || len(m.Parts) == 0 {
		t.Fatalf("fixture: final active path not readable: status=%s err=%v", st, err)
	}
	p, err := f.s.Progress(f.ctx, pa, "a", "sc")
	if err != nil {
		t.Fatal(err)
	}
	d := f.diff(pa, "a")
	if p.SourceStatus == model.ReadDenied && !sameSet(d.Changed, "sc") {
		t.Fatalf("recovery masked by off-path denial: checks=%d manifest=%s progress=%s diff=%+v", checks, st, p.SourceStatus, d)
	}
}
