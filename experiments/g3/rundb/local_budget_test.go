package rundb_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
	"github.com/YegorMy/minerva/experiments/evalkit/rundb"
)

// Local money accounting uses synthetic SQLite databases only.

const (
	usd1 = 1_000_000_000_000
)

// ---- R6: Resolve, identity, allocation ids ----

// ---- A11: ledger routing ----

// openJob opens two handles on one run.db (the same job seen from two goroutines or a restart).
func openJob(t *testing.T, dir string, s rundb.RunSpec, tasks int) (*rundb.DB, *rundb.DB) {
	t.Helper()
	d1, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d1.EnsureRun(s); err != nil {
		t.Fatal(err)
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

func TestIndependentJobsRespectLocalCapsAcrossRestart(t *testing.T) {
	// Independent databases each enforce their own caps across both handles.
	sa, sb := localSpec("jobA", 6, 400), localSpec("jobB", 45, 4)
	sa.StageCapPico = 5*usd1 + usd1/2
	dirA, dirB := t.TempDir(), t.TempDir()
	a1, a2 := openJob(t, dirA, sa, 12)
	b1, b2 := openJob(t, dirB, sb, 12)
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

func TestAdmissionRefusalZeroHTTP(t *testing.T) {
	s := localSpec("jobA", 2, 705)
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
	d2, _ := openJob(t, t.TempDir(), localSpec("jobE", 2, 705), 1)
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
	// sub-cap 1.5 reserves: one attempt fits, a second concurrent one does not
	s := localSpec("jobA", 2, 705)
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

func localSpec(scope string, capUSD int64, callsCap int) rundb.RunSpec {
	return rundb.RunSpec{Scope: scope, Kind: "judge", PlanSHA: h("plan"), StageCapPico: capUSD * usd1, CallsCap: callsCap, Billing: rundb.BillingMetered, MaxAttempts: 3, Retry: []string{"transport", "http_status"}, Extra: "judge-api"}
}
