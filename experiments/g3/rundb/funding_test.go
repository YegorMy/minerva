package rundb_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aluna/minerva/experiments/evalkit/ident"
	"aluna/minerva/experiments/evalkit/rundb"
)

// Slice C (RFC-014 anthropic backend, A11 + R6): the Anthropic ledger is a second funding
// source. These tests never touch a real ledger: every path is under t.TempDir().

const (
	usd1   = 1_000_000_000_000
	usd100 = 100 * usd1
)

func anthFunding(t testing.TB) rundb.Funding {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "anthropic-budget")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return rundb.Funding{Source: rundb.FundingAnthropic, LedgerPath: filepath.Join(dir, "ledger.jsonl")}
}

func anthAlloc(f rundb.Funding, scope, stage string, capUSD int64, parent string) rundb.Allocation {
	return rundb.Allocation{Scope: scope, Stage: stage, CapPico: capUSD * usd1, CallsCap: 705, Funding: f,
		Binding: rundb.ExecBinding{CanonicalRoot: "/runs/" + scope, RunDBID: "db-" + scope, InstanceID: "inst-" + scope, ParentPlanID: h(parent)}}
}

func anthSpec(scope string, capUSD int64, callsCap int, f rundb.Funding) rundb.RunSpec {
	a := anthAlloc(f, scope, "judge", capUSD, "plan")
	return rundb.RunSpec{Scope: scope, Kind: "judge", PlanSHA: h("plan"), AllocationID: a.ID(), StageCapPico: capUSD * usd1, CallsCap: callsCap,
		Billing: rundb.BillingMetered, MaxAttempts: 3, Retry: []string{"transport", "http_status"}, Extra: "judge-api", Funding: f}
}

// ---- R6: Resolve, identity, allocation ids ----

func TestFundingResolve(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "l.jsonl")
	cases := []struct {
		name string
		in   rundb.Funding
		want rundb.ResolvedFunding
		bad  bool
	}{
		{"zero is the legacy G3 funding", rundb.Funding{}, rundb.ResolvedFunding{Source: "g3-openai", TotalCapPico: 40 * usd1}, false},
		{"g3-openai keeps path and total", rundb.Funding{Source: "g3-openai", LedgerPath: "rel/or/abs", TotalCapPico: 7}, rundb.ResolvedFunding{Source: "g3-openai", LedgerPath: "rel/or/abs", TotalCapPico: 7}, false},
		{"anthropic is fixed at $100", rundb.Funding{Source: "anthropic", LedgerPath: abs}, rundb.ResolvedFunding{Source: "anthropic", LedgerPath: abs, TotalCapPico: usd100}, false},
		{"anthropic explicit $100 ok", rundb.Funding{Source: "anthropic", LedgerPath: abs, TotalCapPico: usd100}, rundb.ResolvedFunding{Source: "anthropic", LedgerPath: abs, TotalCapPico: usd100}, false},
		{"anthropic other total", rundb.Funding{Source: "anthropic", LedgerPath: abs, TotalCapPico: 5 * usd1}, rundb.ResolvedFunding{}, true},
		{"anthropic needs a path", rundb.Funding{Source: "anthropic"}, rundb.ResolvedFunding{}, true},
		{"anthropic relative path", rundb.Funding{Source: "anthropic", LedgerPath: "ledger.jsonl"}, rundb.ResolvedFunding{}, true},
		{"anthropic unclean path", rundb.Funding{Source: "anthropic", LedgerPath: abs + "/../x"}, rundb.ResolvedFunding{}, true},
		{"unknown source", rundb.Funding{Source: "voyage", LedgerPath: abs}, rundb.ResolvedFunding{}, true},
		{"negative total", rundb.Funding{Source: "g3-openai", TotalCapPico: -1}, rundb.ResolvedFunding{}, true},
	}
	for _, c := range cases {
		got, err := c.in.Resolve()
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted %+v", c.name, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v err=%v want %+v", c.name, got, err, c.want)
		}
	}
}

// The legacy ids are the pre-slice-C bytes: an empty (or explicit g3-openai) funding must not
// change them, the Anthropic funding must be part of the v2 hash and never be dropped.
func TestAllocationIDLegacyGolden(t *testing.T) {
	judge := rundb.Allocation{Scope: "g3-cal-judge", Stage: "judge", CallsCap: 705,
		Binding: rundb.ExecBinding{CanonicalRoot: "/r", RunDBID: "x", InstanceID: "i", ParentPlanID: h("p")}}
	answerA := rundb.Allocation{Scope: "g3-cal-answer", Stage: "answer", CapPico: 3 * usd1, CallsCap: 470,
		Binding: rundb.ExecBinding{CanonicalRoot: "/r", RunDBID: "x", InstanceID: "i", ParentPlanID: h("plan-1")}}
	const goldJudge = "7beba26c7f0e72b2566fb87d0d05eeaafa5a541b66ca3bff3a6c301a37253f87"
	const goldAnswer = "fb8c41f6815c3d4ae579b1b434597f1913ec9117288d6601962d885fc62d709f"
	if judge.ID() != goldJudge || answerA.ID() != goldAnswer {
		t.Fatalf("legacy allocation id changed: %s %s", judge.ID(), answerA.ID())
	}
	for _, f := range []rundb.Funding{{Source: "g3-openai"}, {Source: "g3-openai", LedgerPath: "/x/ledger.jsonl", TotalCapPico: 9}, {LedgerPath: "/anything"}} {
		a := judge
		a.Funding = f
		if a.ID() != goldJudge {
			t.Errorf("legacy funding %+v changed the id", f)
		}
	}
	f1 := rundb.Funding{Source: "anthropic", LedgerPath: "/ab/ledger.jsonl"}
	f2 := rundb.Funding{Source: "anthropic", LedgerPath: "/cd/ledger.jsonl"}
	a1, a2 := judge, judge
	a1.Funding, a2.Funding = f1, f2
	if a1.ID() == "" || a1.ID() == goldJudge || a1.ID() == a2.ID() {
		t.Fatalf("anthropic id: %s %s (must differ from legacy and by ledger path)", a1.ID(), a2.ID())
	}
	bad := judge
	bad.Funding = rundb.Funding{Source: "anthropic", LedgerPath: "relative"}
	if bad.ID() != "" {
		t.Fatal("an unresolvable funding must not produce an id")
	}
}

func TestRunSpecFundingIdentityDrift(t *testing.T) {
	f := anthFunding(t)
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := anthSpec("jv", 10, 705, f)
	row, err := d.EnsureRun(s)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := f.Resolve()
	got, err := row.Funding.Resolve()
	if err != nil || got != want {
		t.Fatalf("stored funding %+v err=%v want %+v", row.Funding, err, want)
	}
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatalf("same funding: %v", err)
	}
	// a DB copied next to another ledger, or re-run without funding, is identity drift
	moved := s
	moved.Funding.LedgerPath = filepath.Join(t.TempDir(), "elsewhere.jsonl")
	if _, err := d.EnsureRun(moved); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("moved ledger: %v", err)
	}
	legacy := s
	legacy.Funding = rundb.Funding{}
	if _, err := d.EnsureRun(legacy); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("funding dropped: %v", err)
	}
	// the legacy path is not part of a legacy identity (byte for byte as before)
	d2, _ := rundb.Open(t.TempDir())
	defer d2.Close()
	ls := spec("legacy")
	ls.Funding = rundb.Funding{Source: "g3-openai", LedgerPath: "/a/ledger.jsonl"}
	if _, err := d2.EnsureRun(ls); err != nil {
		t.Fatal(err)
	}
	ls.Funding.LedgerPath = "/b/ledger.jsonl"
	if _, err := d2.EnsureRun(ls); err != nil {
		t.Fatalf("legacy ledger path became part of the identity: %v", err)
	}
	bad := spec("bad")
	bad.Funding = rundb.Funding{Source: "anthropic", LedgerPath: "relative"}
	if _, err := d2.EnsureRun(bad); err == nil {
		t.Fatal("unresolvable funding accepted into a run identity")
	}
}

// ---- A11: ledger routing ----

func TestAnthropicAllocationOnlyInOwnLedger(t *testing.T) {
	g3 := filepath.Join(t.TempDir(), "g3-budget", "ledger.jsonl")
	if err := os.MkdirAll(filepath.Dir(g3), 0o700); err != nil {
		t.Fatal(err)
	}
	g3Seed := `{"stage":"dev-r1","usd":"1.449","unknown_reserve_usd":"0.122","open_reserve_usd":"0"}` + "\n"
	if err := os.WriteFile(g3, []byte(g3Seed), 0o600); err != nil {
		t.Fatal(err)
	}
	f := anthFunding(t)
	a := anthAlloc(f, "g3-cal-judge", "judge", 8, "plan")
	id, err := rundb.SealAllocation(a, t0)
	if err != nil || id != a.ID() {
		t.Fatalf("seal %q %v", id, err)
	}
	if b, _ := os.ReadFile(g3); string(b) != g3Seed {
		t.Fatalf("the G3 ledger changed: %q", b)
	}
	ls := lines(t, f.LedgerPath)
	if len(ls) != 1 || ls[0]["kind"] != "allocation" || ls[0]["allocation_id"] != id || ls[0]["funding_source"] != "anthropic" || ls[0]["cap_usd"] != "8" {
		t.Fatalf("anthropic ledger: %v", ls)
	}
	if id2, err := rundb.SealAllocation(a, t0.Add(time.Hour)); err != nil || id2 != id || len(lines(t, f.LedgerPath)) != 1 {
		t.Fatalf("re-seal must be idempotent: %q %v", id2, err)
	}

	// settle: the result carries the funding recorded in the scope; only that ledger gets the line
	d, err := rundb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.EnsureRun(anthSpec("g3-cal-judge", 8, 705, f)); err != nil {
		t.Fatal(err)
	}
	res, err := d.Settle("g3-cal-judge", t0)
	if err != nil {
		t.Fatal(err)
	}
	rf, _ := f.Resolve()
	if res.Funding != rf {
		t.Fatalf("settle result funding %+v want %+v", res.Funding, rf)
	}
	other := rf
	other.LedgerPath = g3
	for name, bad := range map[string]rundb.ResolvedFunding{
		"g3 ledger path": other,
		"wrong source":   {Source: "g3-openai", LedgerPath: rf.LedgerPath, TotalCapPico: rf.TotalCapPico},
		"wrong total":    {Source: "anthropic", LedgerPath: rf.LedgerPath, TotalCapPico: 40 * usd1},
		"empty":          {},
	} {
		if err := rundb.SettleAllocation(res, bad, "rep", t0); !errors.Is(err, rundb.ErrFundingMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if b, _ := os.ReadFile(g3); string(b) != g3Seed || len(lines(t, f.LedgerPath)) != 1 {
		t.Fatal("a refused settlement wrote a line")
	}
	if err := rundb.SettleAllocation(res, rf, "rep", t0); err != nil {
		t.Fatal(err)
	}
	if err := rundb.SettleAllocation(res, rf, "rep", t0.Add(time.Hour)); err != nil {
		t.Fatalf("settle twice: %v", err)
	}
	ls = lines(t, f.LedgerPath)
	if len(ls) != 2 || ls[1]["kind"] != "settlement" {
		t.Fatalf("anthropic ledger after settle: %v", ls)
	}
	if b, _ := os.ReadFile(g3); string(b) != g3Seed {
		t.Fatal("settlement leaked into the G3 ledger")
	}
	// a legacy scope never settles into an anthropic ledger
	legacy := rundb.SettleResult{AllocationID: id}
	if err := rundb.SettleAllocation(legacy, rf, "rep", t0); !errors.Is(err, rundb.ErrFundingMismatch) {
		t.Fatalf("legacy result settled with anthropic funding: %v", err)
	}
}

func TestAnthropicSealCountsEveryConsumerAnd100(t *testing.T) {
	f := anthFunding(t)
	if err := os.MkdirAll(filepath.Dir(f.LedgerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// another consumer of the credit (a source-first audit) already spent $30 under its own plan
	other := `{"stage":"audit-1","usd":"29","unknown_reserve_usd":"1","open_reserve_usd":"0"}` + "\n"
	if err := os.WriteFile(f.LedgerPath, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rundb.SealAllocation(anthAlloc(f, "jv", "judge", 60, "plan-A"), t0); err != nil {
		t.Fatalf("30+60 fits: %v", err)
	}
	// ParentPlanID is attribution only: a different plan does not get a fresh $100
	if _, err := rundb.SealAllocation(anthAlloc(f, "ref", "judge-reference", 11, "plan-B"), t0); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("30+60+11 must exceed $100: %v", err)
	}
	if _, err := rundb.SealAllocation(anthAlloc(f, "ref", "judge-reference", 10, "plan-B"), t0); err != nil {
		t.Fatalf("exactly $100 fits: %v", err)
	}
	// a closed allocation counts what it spent, not its cap
	res := rundb.SettleResult{AllocationID: anthAlloc(f, "jv", "judge", 60, "plan-A").ID(), Funding: mustResolve(t, f)}
	if err := rundb.SettleAllocation(res, mustResolve(t, f), "r", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := rundb.SealAllocation(anthAlloc(f, "x", "judge", 60, "plan-C"), t0); err != nil {
		t.Fatalf("released cap must be reusable: %v", err)
	}
}

func mustResolve(t testing.TB, f rundb.Funding) rundb.ResolvedFunding {
	t.Helper()
	r, err := f.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// openJob opens two handles on one run.db (the same job seen from two goroutines or a restart).
func openJob(t *testing.T, dir string, s rundb.RunSpec, tasks int) (*rundb.DB, *rundb.DB) {
	t.Helper()
	d1, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// the job's own allocation, bound to this run directory and instance, as judge.Register seals it
	alloc := rundb.Allocation{Scope: s.Scope, Stage: "judge", CapPico: s.StageCapPico, CallsCap: s.CallsCap, Funding: s.Funding,
		Binding: rundb.ExecBinding{RunDBID: "db-" + s.Scope, ParentPlanID: h("plan")}}
	s.AllocationID = alloc.ID()
	row, err := d1.EnsureRun(s)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	alloc.Binding.CanonicalRoot, alloc.Binding.InstanceID = root, row.InstanceID
	if err := d1.BindAllocation(alloc); err != nil {
		t.Fatalf("bind %s: %v", s.Scope, err)
	}
	if _, err := rundb.SealAllocation(alloc, t0); err != nil {
		t.Fatalf("seal %s: %v", s.Scope, err)
	}
	var ts []rundb.TaskSpec
	for i := 0; i < tasks; i++ {
		id := s.Scope + "-t" + string(rune('a'+i))
		ts = append(ts, rundb.TaskSpec{TaskID: id, Kind: s.Kind, Scope: s.Scope, Cell: "raw", QID: id, RequestSHA: h(id), State: rundb.StateUnrun})
	}
	if err := d1.AddTasks(ts); err != nil {
		t.Fatal(err)
	}
	d2, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d1.Close(); d2.Close() })
	return d1, d2
}

func blockedTasks(t *testing.T, d *rundb.DB, scope string) []string {
	t.Helper()
	rows, err := d.Tasks(scope)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.State == rundb.StateBudgetBlocked {
			out = append(out, r.TaskID)
		}
	}
	return out
}

func TestTwoConcurrentJobsRespectCallsAndSubcapAnd100(t *testing.T) {
	f := anthFunding(t)
	if err := os.MkdirAll(filepath.Dir(f.LedgerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// two jobs share the credit: 45 + 45; a third of $20 does not fit under $100 with them ($10 spent elsewhere)
	if err := os.WriteFile(f.LedgerPath, []byte(`{"stage":"audit","usd":"10","unknown_reserve_usd":"0","open_reserve_usd":"0"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// jobs: A has a $5.5 sub-cap (5 reserves of $1), B a calls cap of 4
	sa, sb := anthSpec("jobA", 6, 400, f), anthSpec("jobB", 45, 4, f)
	sa.StageCapPico = 5*usd1 + usd1/2
	dirA, dirB := t.TempDir(), t.TempDir()
	a1, a2 := openJob(t, dirA, sa, 12) // seals the allocations of A and B
	b1, b2 := openJob(t, dirB, sb, 12)
	if _, err := rundb.SealAllocation(anthAlloc(f, "jobC", "judge", 39, "plan"), t0); err != nil {
		t.Fatalf("10+5.5+45+39 fits: %v", err)
	}
	if _, err := rundb.SealAllocation(anthAlloc(f, "jobD", "judge", 1, "plan"), t0); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("a job over $100 sealed: %v", err)
	}

	var okA, okB atomic.Int64
	var wg sync.WaitGroup
	run := func(d *rundb.DB, scope string, n *atomic.Int64, from int) {
		defer wg.Done()
		for i := from; i < 12; i += 2 {
			id := scope + "-t" + string(rune('a'+i))
			_, err := d.Admit(rundb.AdmitIn{TaskID: id, RunnerFP: "fp", ReservePico: usd1, Now: t0})
			switch {
			case err == nil:
				n.Add(1)
			case ident.CodeOf(err) != ident.CodeBudget:
				t.Errorf("%s: %v", id, err)
			}
		}
	}
	wg.Add(4)
	go run(a1, "jobA", &okA, 0)
	go run(a2, "jobA", &okA, 1)
	go run(b1, "jobB", &okB, 0)
	go run(b2, "jobB", &okB, 1)
	wg.Wait()
	if okA.Load() != 5 || okB.Load() != 4 {
		t.Fatalf("admitted A=%d (sub-cap fits 5) B=%d (calls cap 4)", okA.Load(), okB.Load())
	}
	exA, _ := a1.Exposure("jobA")
	if exA.Total() != 5*usd1 || exA.Total() > sa.StageCapPico {
		t.Fatalf("A exposure %+v", exA)
	}
	if n, _ := b1.Calls("jobB"); n != 4 {
		t.Fatalf("B calls %d", n)
	}

	// restart: running attempts become unknown, their reserves stay held, nothing new fits
	a1.Close()
	a2.Close()
	b1.Close()
	b2.Close()
	ra, err := rundb.Open(dirA)
	if err != nil {
		t.Fatal(err)
	}
	defer ra.Close()
	if n, err := ra.RecoverRunning(t0.Add(time.Minute)); err != nil || n != 5 {
		t.Fatalf("recover %d %v", n, err)
	}
	ex, _ := ra.Exposure("jobA")
	if ex.UnknownReservePico != 5*usd1 || ex.OpenReservePico != 0 {
		t.Fatalf("restart dropped the unknown reserves: %+v", ex)
	}
	blockedA := blockedTasks(t, ra, "jobA")
	if len(blockedA) < 3 {
		t.Fatalf("expected refused tasks, got %v", blockedA)
	}
	if _, err := ra.Admit(rundb.AdmitIn{TaskID: blockedA[0], RunnerFP: "fp", ReservePico: usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("restart minted budget: %v", err)
	}
	rb, err := rundb.Open(dirB)
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	if _, err := rb.RecoverRunning(t0); err != nil {
		t.Fatal(err)
	}
	if _, err := rb.Admit(rundb.AdmitIn{TaskID: blockedTasks(t, rb, "jobB")[0], RunnerFP: "fp", ReservePico: usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("restart reset the calls cap: %v", err)
	}
	// a proven cost releases exactly the difference of one reserve, and only that
	rows, _ := ra.Tasks("jobA")
	var unknownAttempt string
	for _, r := range rows {
		if r.State == rundb.StateUnknown {
			atts, _ := ra.Attempts(r.TaskID)
			unknownAttempt = atts[0].ID
			break
		}
	}
	if unknownAttempt == "" {
		t.Fatal("no unknown attempt to reconcile")
	}
	if err := ra.Reconcile(unknownAttempt, usd1/10, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := ra.Admit(rundb.AdmitIn{TaskID: blockedA[0], RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatalf("0.9 released but 1.0 refused? (4+0.1+1 <= 5.5): %v", err)
	}
	if _, err := ra.Admit(rundb.AdmitIn{TaskID: blockedA[1], RunnerFP: "fp", ReservePico: usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("5.1+1 > 5.5 must be refused: %v", err)
	}
}

// The $100 is checked on every admission against the whole ledger, not only at seal time: a
// line another consumer appends later cannot be overspent by a job that was sealed before it.
func TestAdmissionChecksTheLedgerCeiling(t *testing.T) {
	f := anthFunding(t)
	s := anthSpec("jobA", 50, 705, f)
	d, _ := openJob(t, t.TempDir(), s, 3)
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatal(err)
	}
	ledger, _ := os.ReadFile(f.LedgerPath)
	over := `{"stage":"audit-late","usd":"51","unknown_reserve_usd":"0","open_reserve_usd":"0"}` + "\n"
	if err := os.WriteFile(f.LedgerPath, append(ledger, over...), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-tb", RunnerFP: "fp", ReservePico: usd1, Now: t0})
	if ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("admission ignored the ledger ceiling: %v", err)
	}
	if n, _ := d.Calls("jobA"); n != 1 {
		t.Fatalf("a refused admission left an attempt: %d calls", n)
	}
	// an unreadable or malformed ledger refuses closed
	if err := os.WriteFile(f.LedgerPath, []byte("{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-tc", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err == nil {
		t.Fatal("admission passed over a malformed ledger")
	}
}

func TestAdmissionRefusalZeroHTTP(t *testing.T) {
	f := anthFunding(t)
	s := anthSpec("jobA", 2, 705, f)
	d, _ := openJob(t, t.TempDir(), s, 4)
	a1, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-tb", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatal(err)
	}
	// the stage is full: the refusal happens before dispatch, so the caller has no attempt to send
	adm, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-tc", RunnerFP: "fp", ReservePico: usd1, Now: t0})
	if ident.CodeOf(err) != ident.CodeBudget || adm.AttemptID != "" {
		t.Fatalf("over-cap admission: %+v %v", adm, err)
	}
	if atts, _ := d.Attempts("jobA-tc"); len(atts) != 0 {
		t.Fatal("a refused admission created an attempt")
	}
	if state(t, d, "jobA", "jobA-tc") != rundb.StateBudgetBlocked {
		t.Fatal("refused task is not budget_blocked")
	}
	// a reserve above the whole sub-cap can never be admitted, even on an empty stage
	d2, _ := openJob(t, t.TempDir(), anthSpec("jobE", 2, 705, f), 1)
	if _, err := d2.Admit(rundb.AdmitIn{TaskID: "jobE-ta", RunnerFP: "fp", ReservePico: 3 * usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("a reserve above the sub-cap was admitted: %v", err)
	}
	// settle by certainty: proven cost books the cost, the surplus is released
	if _, err := d.Finish(rundb.FinishIn{AttemptID: a1.AttemptID, ClaimSeq: a1.ClaimSeq, Status: "accepted", OutputSHA: h("o"), OutputJSON: "{}", CostPico: usd1 / 100, CostKnown: true, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if ex, _ := d.Exposure("jobA"); ex.SettledPico != usd1/100 || ex.OpenReservePico != usd1 {
		t.Fatalf("exposure after settle %+v", ex)
	}
}

func TestCappedRetryNoNewBudget(t *testing.T) {
	f := anthFunding(t)
	// sub-cap 1.5 reserves: one attempt fits, a second concurrent one does not
	s := anthSpec("jobA", 2, 705, f)
	s.StageCapPico = usd1 + usd1/2
	d, _ := openJob(t, t.TempDir(), s, 2)
	a1, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	// an HTTP error with unproven billing: the failed attempt keeps its reserve as unknown
	if _, err := d.Finish(rundb.FinishIn{AttemptID: a1.AttemptID, ClaimSeq: a1.ClaimSeq, Status: "failed", ErrorCode: "http_status", CostKnown: false, Now: t0}); err != nil {
		t.Fatal(err)
	}
	ex, _ := d.Exposure("jobA")
	if ex.UnknownReservePico != usd1 || ex.Total() != usd1 {
		t.Fatalf("unknown reserve not held: %+v", ex)
	}
	// http_status is on the retry whitelist, yet the retry needs a new reserve the cap does not have
	_, err = d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0})
	if ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("capped retry created new budget: %v", err)
	}
	if atts, _ := d.Attempts("jobA-ta"); len(atts) != 1 {
		t.Fatalf("retry attempt rows: %d", len(atts))
	}
	if ex2, _ := d.Exposure("jobA"); ex2 != ex {
		t.Fatalf("exposure moved on a refused retry: %+v -> %+v", ex, ex2)
	}
	// only a proven cost frees room: reconcile at $0.2 leaves 0.2+1.0 <= 1.5
	if err := d.Reconcile(a1.AttemptID, usd1/5, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatalf("retry after reconcile: %v", err)
	}
}

func TestAttributionByFunding(t *testing.T) {
	g3f := rundb.ResolvedFunding{Source: "g3-openai", TotalCapPico: 40 * usd1}
	af := mustResolve(t, rundb.Funding{Source: "anthropic", LedgerPath: filepath.Join(t.TempDir(), "l.jsonl")})
	at, err := rundb.Attribute([]rundb.StageExposure{
		{Scope: "g3-cal-answer", Billing: rundb.BillingMetered, Funding: g3f, Exposure: rundb.Exposure{SettledPico: 2 * usd1, UnknownReservePico: usd1 / 10}},
		{Scope: "g3-cal-judge", Billing: rundb.BillingMetered, Funding: af, Exposure: rundb.Exposure{SettledPico: 3 * usd1, OpenReservePico: usd1}},
		{Scope: "legacy-judge", Billing: rundb.BillingSubscription, Funding: g3f},
	})
	if err != nil {
		t.Fatal(err)
	}
	if at.TotalAttributedPico != 2*usd1+usd1/10+3*usd1+usd1 {
		t.Fatalf("total_attributed %d", at.TotalAttributedPico)
	}
	if at.ChargedToG3BudgetPico != 2*usd1+usd1/10 {
		t.Fatalf("charged_to_g3_budget %d counts the anthropic stage", at.ChargedToG3BudgetPico)
	}
	if got := at.ByFunding["anthropic"].Total(); got != 4*usd1 {
		t.Fatalf("anthropic line %d", got)
	}
	if len(at.Unpriced) != 1 || at.Unpriced[0] != "legacy-judge" {
		t.Fatalf("a subscription stage must stay unpriced, not zero dollars: %v", at.Unpriced)
	}
	if _, err := rundb.Attribute([]rundb.StageExposure{{Scope: "x", Billing: rundb.BillingMetered, Funding: rundb.ResolvedFunding{Source: "voyage"}}}); err == nil {
		t.Fatal("unknown funding source attributed")
	}
}

// R3 (Sol review): an admission of an Anthropic-funded stage verifies, under the ledger lock,
// that its own allocation is still there, unchanged and open. A lost ledger is not zero spend.
func TestAdmissionGuardsItsOwnAllocation(t *testing.T) {
	for _, mode := range []string{"missing", "empty", "replaced", "settled", "other instance"} {
		t.Run(mode, func(t *testing.T) {
			f := anthFunding(t)
			s := anthSpec("jobA", 50, 705, f)
			dir := t.TempDir()
			d, _ := openJob(t, dir, s, 3)
			if _, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-ta", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
				t.Fatal(err)
			}
			orig, _ := os.ReadFile(f.LedgerPath)
			switch mode {
			case "missing":
				os.Remove(f.LedgerPath)
			case "empty":
				os.WriteFile(f.LedgerPath, nil, 0o600)
			case "replaced":
				os.WriteFile(f.LedgerPath, []byte(strings.Replace(string(orig), `"canonical_root":"`, `"canonical_root":"/elsewhere`, 1)), 0o600)
			case "other instance":
				os.WriteFile(f.LedgerPath, []byte(strings.Replace(string(orig), `"instance_id":"`, `"instance_id":"x`, 1)), 0o600)
			case "settled":
				res, err := d.Settle("jobA", t0)
				_ = res
				if err != nil {
					t.Fatal(err)
				}
				// the run.db is closed by Settle; reopen the scope as if it were still open elsewhere
				id := strings.Split(strings.Split(string(orig), `"allocation_id":"`)[1], `"`)[0]
				line := `{"kind":"settlement","allocation_id":"` + id + `","usd":"0","unknown_reserve_usd":"0","open_reserve_usd":"0","released_usd":"0","report_sha256":"r"}` + "\n"
				os.WriteFile(f.LedgerPath, append(orig, line...), 0o600)
			}
			_, err := d.Admit(rundb.AdmitIn{TaskID: "jobA-tb", RunnerFP: "fp", ReservePico: usd1, Now: t0})
			if err == nil {
				t.Fatalf("%s: admitted", mode)
			}
			if atts, _ := d.Attempts("jobA-tb"); len(atts) != 0 {
				t.Fatalf("%s: a refused admission created an attempt", mode)
			}
		})
	}
}

func TestBindAllocationIsIdempotentAndRequiredForAdmission(t *testing.T) {
	f := anthFunding(t)
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := anthSpec("jobA", 5, 705, f)
	alloc := rundb.Allocation{Scope: "jobA", Stage: "judge", CapPico: s.StageCapPico, CallsCap: s.CallsCap, Funding: f,
		Binding: rundb.ExecBinding{RunDBID: "db", ParentPlanID: h("plan")}}
	s.AllocationID = alloc.ID()
	row, err := d.EnsureRun(s)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(dir)
	alloc.Binding.CanonicalRoot, alloc.Binding.InstanceID = root, row.InstanceID
	if err := d.AddTasks([]rundb.TaskSpec{{TaskID: "t1", Kind: "judge", Scope: "jobA", QID: "q", RequestSHA: h("t1"), State: rundb.StateUnrun}}); err != nil {
		t.Fatal(err)
	}
	// sealed but never bound: admission refuses and creates nothing
	if _, err := rundb.SealAllocation(alloc, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", ReservePico: usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("unbound scope admitted: %v", err)
	}
	if err := d.BindAllocation(alloc); err != nil {
		t.Fatal(err)
	}
	if err := d.BindAllocation(alloc); err != nil {
		t.Fatalf("bind twice: %v", err)
	}
	other := alloc
	other.Binding.RunDBID = "another"
	if err := d.BindAllocation(other); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("a different binding: %v", err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatalf("bound scope: %v", err)
	}
	// legacy funding records nothing
	legacy := alloc
	legacy.Funding = rundb.Funding{}
	if err := d.BindAllocation(legacy); err != nil {
		t.Fatal(err)
	}
}

// E1: a binding must describe the run it funds; an incompatible bind leaves no row, so a later
// correct registration is not poisoned.
func TestBindAllocationMustMatchTheRunAndLeavesNoRow(t *testing.T) {
	f := anthFunding(t)
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := anthSpec("jobA", 50, 705, f)
	good := rundb.Allocation{Scope: "jobA", Stage: "judge", CapPico: s.StageCapPico, CallsCap: s.CallsCap, Funding: f,
		Binding: rundb.ExecBinding{RunDBID: "db", ParentPlanID: h("plan")}}
	s.AllocationID = good.ID()
	row, err := d.EnsureRun(s)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.EvalSymlinks(dir)
	good.Binding.CanonicalRoot, good.Binding.InstanceID = root, row.InstanceID
	mut := map[string]func(a *rundb.Allocation){
		"cap":      func(a *rundb.Allocation) { a.CapPico = usd1 },
		"calls":    func(a *rundb.Allocation) { a.CallsCap = 1 },
		"stage":    func(a *rundb.Allocation) { a.Stage = "other" },
		"parent":   func(a *rundb.Allocation) { a.Binding.ParentPlanID = h("another") },
		"instance": func(a *rundb.Allocation) { a.Binding.InstanceID = "x" },
		"root":     func(a *rundb.Allocation) { a.Binding.CanonicalRoot = "/elsewhere" },
		"funding":  func(a *rundb.Allocation) { a.Funding.LedgerPath = filepath.Join(t.TempDir(), "other.jsonl") },
	}
	for name, m := range mut {
		a := good
		m(&a)
		if err := d.BindAllocation(a); ident.CodeOf(err) != ident.CodeIdentityDrift && ident.CodeOf(err) != ident.CodeUsage {
			t.Errorf("%s: incompatible bind accepted: %v", name, err)
		}
	}
	// nothing was stored: admission still refuses (no binding), and the correct bind then works
	if err := d.AddTasks([]rundb.TaskSpec{{TaskID: "t1", Kind: "judge", Scope: "jobA", QID: "q", RequestSHA: h("t1"), State: rundb.StateUnrun}}); err != nil {
		t.Fatal(err)
	}
	if _, err := rundb.SealAllocation(good, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", ReservePico: usd1, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("a refused bind left a binding: %v", err)
	}
	if err := d.BindAllocation(good); err != nil {
		t.Fatalf("correct bind after refused ones: %v", err)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "t1", RunnerFP: "fp", ReservePico: usd1, Now: t0}); err != nil {
		t.Fatal(err)
	}
}
