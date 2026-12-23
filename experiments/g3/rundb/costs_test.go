package rundb_test

import (
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
)

// Slice 3: the read side the report needs. Known cost is reserve + settle delta; an unknown
// attempt keeps its reserve held and is never a zero cost.
func TestAttemptCostsKnownUnknownAndSubscription(t *testing.T) {
	d, _ := open(t, spec("s"), 4)
	a1, a2, a3 := admit(t, d, "ta", 100), admit(t, d, "tb", 100), admit(t, d, "tc", 100)
	fin(t, d, a1, "accepted", "", 30, true)
	fin(t, d, a2, "accepted", "", 0, false) // metered, usage unknown: cost unknown, reserve held
	_ = a3                                  // still running: reserve only
	cs, err := d.AttemptCosts("s")
	if err != nil {
		t.Fatal(err)
	}
	if c := cs[a1.AttemptID]; !c.Known || c.CostPico != 30 || c.UnknownHeld {
		t.Fatalf("settled attempt %+v", c)
	}
	if c := cs[a2.AttemptID]; c.Known || !c.UnknownHeld || c.ReservePico != 100 {
		t.Fatalf("unknown attempt %+v", c)
	}
	if c := cs[a3.AttemptID]; c.Known || c.UnknownHeld || c.ReservePico != 100 {
		t.Fatalf("running attempt %+v", c)
	}
	if err := d.Reconcile(a2.AttemptID, 45, t0); err != nil {
		t.Fatal(err)
	}
	cs, _ = d.AttemptCosts("s")
	if c := cs[a2.AttemptID]; !c.Known || c.CostPico != 45 || c.UnknownHeld {
		t.Fatalf("reconciled attempt %+v", c)
	}
	// subscription billing is never priced as zero
	sub := spec("sub")
	sub.Kind, sub.Billing = "judge", rundb.BillingSubscription
	d2, _ := open(t, sub, 1)
	a := admit(t, d2, "ta", 0)
	fin(t, d2, a, "accepted", "", 0, true)
	cs, _ = d2.AttemptCosts("sub")
	if c := cs[a.AttemptID]; c.Known || c.Billing != rundb.BillingSubscription {
		t.Fatalf("subscription attempt %+v", c)
	}
}
