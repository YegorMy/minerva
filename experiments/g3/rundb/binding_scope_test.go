package rundb_test

import (
	"os"
	"path/filepath"
	"testing"

	"aluna/minerva/experiments/evalkit/rundb"
)

func TestSolCBindingMustMatchTheRunItFunds(t *testing.T) {
	f, dir := anthFunding(t), t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := anthSpec("jobA", 50, 705, f)
	row, err := d.EnsureRun(s)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A different allocation for the same scope is not the one in RunSpec.
	a := anthAlloc(f, s.Scope, "judge", 1, "plan")
	a.Binding.CanonicalRoot, a.Binding.InstanceID = root, row.InstanceID
	if err := d.BindAllocation(a); err != nil {
		return
	}
	if err := os.WriteFile(f.LedgerPath, []byte("{\"stage\":\"other\",\"usd\":\"99\",\"unknown_reserve_usd\":\"0\",\"open_reserve_usd\":\"0\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rundb.SealAllocation(a, t0); err != nil {
		t.Fatal(err)
	}
	if err := d.AddTasks([]rundb.TaskSpec{
		{TaskID: "a", Kind: "judge", Scope: s.Scope, QID: "a", RequestSHA: h("a"), State: rundb.StateUnrun},
		{TaskID: "b", Kind: "judge", Scope: s.Scope, QID: "b", RequestSHA: h("b"), State: rundb.StateUnrun},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := d.Admit(rundb.AdmitIn{TaskID: id, RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
			t.Fatalf("mismatched binding was stored, but admission rejected later: %v", err)
		}
	}
	ex, err := d.Exposure(s.Scope)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("BindAllocation accepted a $1 allocation for a $50 run with a different AllocationID; $99 elsewhere + open %d pico crosses $100 using public APIs only", ex.OpenReservePico)
}
