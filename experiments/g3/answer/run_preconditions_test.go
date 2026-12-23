package answer_test

import (
	"context"

	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"

	"github.com/YegorMy/minerva/experiments/g3/answer"
	"github.com/YegorMy/minerva/experiments/g3/store"
)

func TestR2RunRefusesAnotherSuitePin(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.seal(t)
	o := f.opts()
	o.Suite.SuiteSHA = ident.HashBytes([]byte("another valid suite"))
	b := newFake(f.profile)
	if _, err := answer.Run(context.Background(), f.dir, b, o); ident.CodeOf(err) != ident.CodeIdentityDrift || b.callCount() != 0 {
		t.Fatalf("%v calls %d", err, b.callCount())
	}
	// the all-accepted resume path checks the pin too
	if _, err := answer.Run(context.Background(), f.dir, b, f.opts()); err != nil {
		t.Fatal(err)
	}
	if _, err := answer.Run(context.Background(), f.dir, b, o); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("resume with another pin: %v", err)
	}
}

func TestR4PlanMustCoverTheFrozenSchedule(t *testing.T) {
	// a full cal plan has all five cells
	f := newFx(t, fxOpts{full: true, nq: 2})
	if p := f.seal(t); len(p.Tasks) != 10 || p.CheckSchedule() != nil {
		t.Fatalf("full plan %d tasks: %v", len(p.Tasks), p.CheckSchedule())
	}
	// cal with a partial cell set has no escape hatch
	g := newFx(t, fxOpts{full: true, nq: 2})
	g.in.Cells = g.in.Cells[:2]
	if _, _, err := answer.Prepare(g.dir, g.in); ident.CodeOf(err) != ident.CodeDenominator {
		t.Fatalf("partial cal: %v", err)
	}
	// a synthetic partial split is not a production schedule
	h := newFx(t, fxOpts{nq: 2})
	hp, _, err := answer.Prepare(h.dir, h.in)
	if err != nil || hp.CheckSchedule() == nil {
		t.Fatalf("partial test split must not pass CheckSchedule: %v", err)
	}
	// duplicate cell, missing question
	d := newFx(t, fxOpts{nq: 2})
	d.in.Cells = append(d.in.Cells, d.in.Cells[0])
	if _, _, err := answer.Prepare(d.dir, d.in); ident.CodeOf(err) != ident.CodeDuplicateID {
		t.Fatalf("duplicate cell: %v", err)
	}
	m := newFx(t, fxOpts{nq: 2})
	m.in.Questions = m.in.Questions[:1]
	if _, _, err := answer.Prepare(m.dir, m.in); ident.CodeOf(err) != ident.CodeDenominator {
		t.Fatalf("missing question: %v", err)
	}
	_ = store.CalCells
}
