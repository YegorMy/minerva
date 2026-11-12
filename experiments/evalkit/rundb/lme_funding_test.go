package rundb_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
)

func TestLMEFundingPinsItsApprovedRemainderAndLedger(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	db, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f := rundb.Funding{Source: rundb.FundingLMEOpenAI, LedgerPath: filepath.Join(dir, "ledger.jsonl"), TotalCapPico: 100}
	for _, bad := range []rundb.Funding{{Source: f.Source, LedgerPath: f.LedgerPath}, {Source: f.Source, LedgerPath: "relative", TotalCapPico: 100}} {
		if _, err = bad.Resolve(); err == nil {
			t.Fatal("accepted invalid LME funding")
		}
	}
	a := rundb.Allocation{Scope: "lme", Stage: "answer", CapPico: 100, CallsCap: 2, Funding: f, Binding: rundb.ExecBinding{CanonicalRoot: dir, RunDBID: "run.db", ParentPlanID: ident.HashBytes([]byte("plan"))}}
	spec := rundb.RunSpec{Scope: a.Scope, Kind: "answer", PlanSHA: a.Binding.ParentPlanID, AllocationID: a.ID(), StageCapPico: 100, CallsCap: 2, Billing: rundb.BillingMetered, MaxAttempts: 1, Funding: f}
	r, err := db.EnsureRun(spec)
	if err != nil {
		t.Fatal(err)
	}
	a.Binding.InstanceID = r.InstanceID
	if _, err = rundb.SealAllocation(a, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err = db.BindAllocation(a); err != nil {
		t.Fatal(err)
	}
	if err = db.Lease(a.Scope, "test", time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err = db.AddTasks([]rundb.TaskSpec{{TaskID: "t", Kind: "answer", Scope: a.Scope, RequestSHA: ident.HashBytes([]byte("req")), State: rundb.StateUnrun}}); err != nil {
		t.Fatal(err)
	}
	adm, err := db.Admit(rundb.AdmitIn{TaskID: "t", RunnerFP: "fp", ReservePico: 100, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Finish(rundb.FinishIn{AttemptID: adm.AttemptID, ClaimSeq: adm.ClaimSeq, Status: string(rundb.StateUnknown), Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	res, err := db.Settle(a.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rf, _ := f.Resolve()
	if err = rundb.SettleAllocation(res, rf, "report", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := rundb.CommittedPico(f.LedgerPath); err != nil || n != 100 {
		t.Fatalf("unknown reserve lost: %d %v", n, err)
	}
	spec.Funding.TotalCapPico = 200
	if _, err = db.EnsureRun(spec); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("changed remainder reused: %v", err)
	}
	wrong := rf
	wrong.LedgerPath = filepath.Join(dir, "other.jsonl")
	if err = rundb.SettleAllocation(res, wrong, "report", time.Now()); !errors.Is(err, rundb.ErrFundingMismatch) {
		t.Fatalf("wrong ledger settlement: %v", err)
	}
}

func TestBigMemoryFundingIsLedgerBoundWithFixedHundredDollars(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	rf, err := rundb.Funding{Source: rundb.FundingBigMemory, LedgerPath: ledger, TotalCapPico: 100_000_000_000_000}.Resolve()
	if err != nil || !rf.IsLedgerBound() || rf.IsAnthropic() {
		t.Fatalf("big-memory funding: %+v %v", rf, err)
	}
	for _, total := range []int64{0, 99_000_000_000_000, 100_000_000_000_001} {
		if _, err = (rundb.Funding{Source: rundb.FundingBigMemory, LedgerPath: ledger, TotalCapPico: total}).Resolve(); !errors.Is(err, rundb.ErrFundingMismatch) {
			t.Fatalf("total %d accepted: %v", total, err)
		}
	}
	if _, err = (rundb.Funding{Source: rundb.FundingBigMemory, LedgerPath: "relative", TotalCapPico: 100_000_000_000_000}).Resolve(); err == nil {
		t.Fatal("relative ledger accepted")
	}
}
