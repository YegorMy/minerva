package answer_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
	"aluna/minerva/experiments/g3/answer"
	"aluna/minerva/experiments/g3/store"
)

func TestR1RunNeedsTheAcknowledgedAllocation(t *testing.T) {
	f := newFx(t, fxOpts{})
	f.seal(t)
	ledger := f.in.Budget.LedgerPath
	orig, _ := os.ReadFile(ledger)
	cases := map[string]func(){
		"no ledger path": func() { f.in.Budget.LedgerPath = "" },
		"missing ledger": func() { f.in.Budget.LedgerPath = filepath.Join(t.TempDir(), "none.jsonl") },
		"changed instance": func() {
			os.WriteFile(ledger, []byte(strings.Replace(string(orig), `"instance_id":"`, `"instance_id":"x`, 1)), 0o600)
		},
		"other root": func() {
			os.WriteFile(ledger, []byte(strings.Replace(string(orig), `"canonical_root":"`, `"canonical_root":"/elsewhere`, 1)), 0o600)
		},
		"closed allocation": func() {
			id := strings.Split(strings.Split(string(orig), `"allocation_id":"`)[1], `"`)[0]
			if err := rundb.SettleAllocation(rundb.SettleResult{AllocationID: id}, rundb.ResolvedFunding{Source: rundb.FundingG3OpenAI, LedgerPath: ledger}, "r", time.Now()); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, mod := range cases {
		os.WriteFile(ledger, orig, 0o600)
		f.in.Budget.LedgerPath = ledger
		mod()
		b := newFake(f.profile)
		_, err := answer.Run(context.Background(), f.dir, b, f.opts())
		if err == nil || b.callCount() != 0 {
			t.Errorf("%s: run err=%v calls=%d", name, err, b.callCount())
		}
	}
	os.WriteFile(ledger, orig, 0o600)
	f.in.Budget.LedgerPath = ledger
	b := newFake(f.profile)
	if rep, err := answer.Run(context.Background(), f.dir, b, f.opts()); err != nil || rep.Accepted != 6 {
		t.Fatalf("legitimate run %+v %v", rep, err)
	}
}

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
