package rundb_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aluna/minerva/experiments/g3/ident"
	"aluna/minerva/experiments/g3/rundb"
	"aluna/minerva/runner"
)

var t0 = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

func h(s string) ident.SHA256 { return ident.HashBytes([]byte(s)) }

func spec(scope string) rundb.RunSpec {
	return rundb.RunSpec{Scope: scope, Kind: "answer", PlanSHA: h("plan"), AllocationID: "alloc-1", StageCapPico: 300, CallsCap: 10,
		Billing: rundb.BillingMetered, MaxAttempts: 2, Retry: []string{"transport", "http_status", "protocol_error"}, Extra: "profile+prompt"}
}

func open(t *testing.T, s rundb.RunSpec, n int) (*rundb.DB, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatal(err)
	}
	var ts []rundb.TaskSpec
	for i := 0; i < n; i++ {
		id := "t" + string(rune('a'+i))
		ts = append(ts, rundb.TaskSpec{TaskID: id, Kind: s.Kind, Scope: s.Scope, Cell: "raw", QID: "q" + id, RequestSHA: h(id), State: rundb.StateUnrun})
	}
	if err := d.AddTasks(ts); err != nil {
		t.Fatal(err)
	}
	return d, dir
}

func admit(t *testing.T, d *rundb.DB, task string, reserve int64) rundb.Admission {
	t.Helper()
	a, err := d.Admit(rundb.AdmitIn{TaskID: task, RunnerFP: "fp", ReservePico: reserve, Now: t0})
	if err != nil {
		t.Fatalf("admit %s: %v", task, err)
	}
	return a
}

func fin(t *testing.T, d *rundb.DB, a rundb.Admission, status, code string, cost int64, known bool) bool {
	t.Helper()
	in := rundb.FinishIn{AttemptID: a.AttemptID, ClaimSeq: a.ClaimSeq, Status: status, ErrorCode: code, CostPico: cost, CostKnown: known, Now: t0.Add(time.Second)}
	if status == "accepted" {
		in.OutputSHA, in.OutputJSON = h("out"), `{"answer":"x"}`
	}
	ok, err := d.Finish(in)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func state(t *testing.T, d *rundb.DB, scope, task string) rundb.State {
	t.Helper()
	ts, err := d.Tasks(scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.TaskID == task {
			return x.State
		}
	}
	t.Fatalf("no task %s", task)
	return ""
}

func TestG09AdmissionIsAtomicAgainstStageCap(t *testing.T) {
	d, _ := open(t, spec("s"), 5)
	a1, a2, a3 := admit(t, d, "ta", 100), admit(t, d, "tb", 100), admit(t, d, "tc", 100)
	_, err := d.Admit(rundb.AdmitIn{TaskID: "td", RunnerFP: "fp", ReservePico: 100, Now: t0})
	if ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("fourth admit over the cap: %v", err)
	}
	if state(t, d, "s", "td") != rundb.StateBudgetBlocked {
		t.Fatal("blocked task is not budget_blocked")
	}
	ex, _ := d.Exposure("s")
	if ex.OpenReservePico != 300 || ex.Total() != 300 {
		t.Fatalf("exposure %+v", ex)
	}
	fin(t, d, a1, "accepted", "", 30, true)
	if ex, _ = d.Exposure("s"); ex.SettledPico != 30 || ex.OpenReservePico != 200 {
		t.Fatalf("after settle %+v", ex)
	}
	fin(t, d, a2, "accepted", "", 10, true)
	_ = a3
	// the released reserve (300-30-10-100=160) lets a budget_blocked task re-enter admission
	admit(t, d, "td", 100)
}

func TestG09SubscriptionIsNotZeroUSD(t *testing.T) {
	s := spec("j")
	s.Kind, s.Billing, s.CallsCap = "judge", rundb.BillingSubscription, 2
	d, _ := open(t, s, 3)
	a := admit(t, d, "ta", 0)
	in := rundb.FinishIn{AttemptID: a.AttemptID, ClaimSeq: a.ClaimSeq, Status: "accepted", OutputSHA: h("o"), OutputJSON: "{}", Now: t0}
	it, ot := int64(120), int64(7)
	in.Usage = runner.Usage{AdapterAttempts: 1, InputTokens: &it, OutputTokens: &ot}
	if _, err := d.Finish(in); err != nil {
		t.Fatal(err)
	}
	admit(t, d, "tb", 0)
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "tc", RunnerFP: "fp", Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("calls cap not enforced: %v", err)
	}
	var buf bytes.Buffer
	if err := d.ExportLedger(&buf); err != nil {
		t.Fatal(err)
	}
	var sawTokens bool
	for _, ln := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(ln), &row); err != nil {
			t.Fatalf("ledger line %q: %v", ln, err)
		}
		if row["billing"] != "subscription" {
			t.Fatalf("billing %v", row["billing"])
		}
		if v, ok := row["delta_pico"]; ok && v != nil {
			t.Fatalf("subscription row carries a USD amount: %v", row)
		}
		if row["input_tokens"] == float64(120) {
			sawTokens = true
		}
	}
	if !sawTokens {
		t.Fatal("subscription tokens are not recorded")
	}
	if n, _ := d.Calls("j"); n != 2 {
		t.Fatalf("calls %d", n)
	}
}

func TestG09UnknownUsageKeepsTheReserve(t *testing.T) {
	d, _ := open(t, spec("s"), 4)
	a := admit(t, d, "ta", 100)
	fin(t, d, a, "unknown", "unknown_outcome", 0, false)
	b := admit(t, d, "tb", 100)
	fin(t, d, b, "failed", "transport", 0, false) // failed, cost not reported: unknown cost
	ex, _ := d.Exposure("s")
	if ex.UnknownReservePico != 200 || ex.SettledPico != 0 || ex.OpenReservePico != 0 {
		t.Fatalf("exposure %+v", ex)
	}
	// unknown never retried; failed(transport) is retryable
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "ta", RunnerFP: "fp", ReservePico: 100, Now: t0}); !errors.Is(err, rundb.ErrNotDispatchable) {
		t.Fatalf("unknown task redispatched: %v", err)
	}
	// reconcile proves the outcome and settles the reserve
	atts, _ := d.Attempts("ta")
	if err := d.Reconcile(atts[0].ID, 40, t0); err != nil {
		t.Fatal(err)
	}
	if ex, _ = d.Exposure("s"); ex.UnknownReservePico != 100 || ex.SettledPico != 40 {
		t.Fatalf("after reconcile %+v", ex)
	}
}

func TestG09SettleClosesAdmissionAndKeepsUnknownReserve(t *testing.T) {
	d, _ := open(t, spec("s"), 3)
	a := admit(t, d, "ta", 100)
	fin(t, d, a, "unknown", "unknown_outcome", 0, false)
	b := admit(t, d, "tb", 100)
	fin(t, d, b, "accepted", "", 20, true)
	r, err := d.Settle("s", t0)
	if err != nil || !r.Newly || r.UnknownReservePico != 100 || r.SettledPico != 20 || r.ReleasedPico != 180 {
		t.Fatalf("settle %+v %v", r, err)
	}
	if row, _ := d.Run("s"); row.AllocationState != rundb.AllocClosed {
		t.Fatalf("state %s", row.AllocationState)
	}
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "tc", RunnerFP: "fp", ReservePico: 10, Now: t0}); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("resume after settle admitted a call: %v", err)
	}
	r2, err := d.Settle("s", t0.Add(time.Hour))
	if err != nil || r2.Newly || r2.ReleasedPico != r.ReleasedPico {
		t.Fatalf("settle is not idempotent: %+v %v", r2, err)
	}
	// reconcile of a late result is still allowed after the close
	atts, _ := d.Attempts("ta")
	if err := d.Reconcile(atts[0].ID, 55, t0); err != nil {
		t.Fatal(err)
	}
}

func TestG09JudgeVersionsShareOneCallsCap(t *testing.T) {
	s := spec("g3-cal-judge")
	s.Kind, s.Billing, s.CallsCap = "judge", rundb.BillingSubscription, 5
	dir := t.TempDir()
	d, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatal(err)
	}
	var ts []rundb.TaskSpec
	for _, v := range []string{"v1", "v2"} {
		for i := 0; i < 3; i++ {
			ts = append(ts, rundb.TaskSpec{TaskID: v + "/t" + string(rune('a'+i)), Kind: "judge", Scope: s.Scope, QID: "q", RequestSHA: h(v + string(rune(i))), State: rundb.StateUnrun})
		}
	}
	if err := d.AddTasks(ts); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range ts {
		if _, err := d.Admit(rundb.AdmitIn{TaskID: x.TaskID, RunnerFP: "fp", Now: t0}); err == nil {
			n++
		} else if ident.CodeOf(err) != ident.CodeBudget {
			t.Fatal(err)
		}
	}
	if n != 5 {
		t.Fatalf("two judge versions made %d calls, cap is 5", n)
	}
}

func TestG08TwoHandlesNeverDispatchOneTaskTwice(t *testing.T) {
	d1, dir := open(t, spec("s"), 1)
	d2, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for _, d := range []*rundb.DB{d1, d2, d1, d2} {
		wg.Add(1)
		go func(d *rundb.DB) {
			defer wg.Done()
			if _, err := d.Admit(rundb.AdmitIn{TaskID: "ta", RunnerFP: "fp", ReservePico: 10, Now: t0}); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(d)
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d admissions of one task", won)
	}
}

func TestG08StaleFenceKeepsLateResultAsEvidenceOnly(t *testing.T) {
	d, _ := open(t, spec("s"), 1)
	a := admit(t, d, "ta", 100)
	if n, err := d.RecoverRunning(t0.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	if state(t, d, "s", "ta") != rundb.StateUnknown {
		t.Fatal("running attempt without result must become unknown")
	}
	if fin(t, d, a, "accepted", "", 10, true) {
		t.Fatal("stale claim applied")
	}
	atts, _ := d.Attempts("ta")
	if atts[0].LateResultSHA != h("out") || atts[0].Status != "unknown" {
		t.Fatalf("late result not kept as evidence: %+v", atts[0])
	}
	tr, _ := d.Tasks("s")
	if tr[0].SelectedAttemptID != "" {
		t.Fatal("late result selected")
	}
	if ex, _ := d.Exposure("s"); ex.UnknownReservePico != 100 {
		t.Fatalf("reserve released by a late result: %+v", ex)
	}
}

func TestG08RetryWhitelistAndAttemptCap(t *testing.T) {
	d, _ := open(t, spec("s"), 5)
	a := admit(t, d, "ta", 10)
	fin(t, d, a, "failed", "transport", 5, true)
	a2 := admit(t, d, "ta", 10)
	if a2.N != 2 || a2.ClaimSeq <= a.ClaimSeq {
		t.Fatalf("second attempt %+v after %+v", a2, a)
	}
	fin(t, d, a2, "failed", "transport", 5, true)
	if _, err := d.Admit(rundb.AdmitIn{TaskID: "ta", RunnerFP: "fp", ReservePico: 10, Now: t0}); !errors.Is(err, rundb.ErrNotDispatchable) {
		t.Fatalf("third attempt: %v", err)
	}
	for i, code := range []string{"refusal", "unknown_outcome", "cancelled"} {
		id := "t" + string(rune('b'+i))
		x := admit(t, d, id, 10)
		fin(t, d, x, "failed", code, 1, true)
		if _, err := d.Admit(rundb.AdmitIn{TaskID: id, RunnerFP: "fp", ReservePico: 10, Now: t0}); !errors.Is(err, rundb.ErrNotDispatchable) {
			t.Fatalf("%s retried outside the whitelist: %v", code, err)
		}
	}
	// a protocol failure is retryable only because the frozen whitelist names it
	p := admit(t, d, "te", 10)
	fin(t, d, p, "protocol_error", "protocol_error", 5, true)
	admit(t, d, "te", 10)
}

func TestG08SemanticOutcomesAreFinalAndSurviveReopen(t *testing.T) {
	d, dir := open(t, spec("s"), 2)
	a := admit(t, d, "ta", 10)
	fin(t, d, a, "accepted", "", 7, true)
	d.Close()
	d2, err := rundb.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	ts, _ := d2.Tasks("s")
	if ts[0].State != rundb.StateAccepted || ts[0].SelectedAttemptID != a.AttemptID || ts[0].SelectedOutputSHA != h("out") {
		t.Fatalf("selection lost across reopen: %+v", ts[0])
	}
	if _, err := d2.Admit(rundb.AdmitIn{TaskID: "ta", RunnerFP: "fp", ReservePico: 10, Now: t0}); !errors.Is(err, rundb.ErrNotDispatchable) {
		t.Fatalf("accepted task redispatched: %v", err)
	}
	atts, _ := d2.Attempts("ta")
	if atts[0].OutputJSON != `{"answer":"x"}` {
		t.Fatalf("durable output %q", atts[0].OutputJSON)
	}
}

func TestG08IdentityDrift(t *testing.T) {
	s := spec("s")
	d, dir := open(t, s, 2)
	if _, err := d.EnsureRun(s); err != nil {
		t.Fatalf("same identity must be idempotent: %v", err)
	}
	for name, mod := range map[string]func(*rundb.RunSpec){
		"cap": func(r *rundb.RunSpec) { r.StageCapPico++ }, "extra": func(r *rundb.RunSpec) { r.Extra = "other profile" },
		"calls": func(r *rundb.RunSpec) { r.CallsCap++ }, "attempts": func(r *rundb.RunSpec) { r.MaxAttempts++ },
		"retry": func(r *rundb.RunSpec) { r.Retry = []string{"refusal"} }, "plan": func(r *rundb.RunSpec) { r.PlanSHA = h("other") },
		"alloc": func(r *rundb.RunSpec) { r.AllocationID = "alloc-2" },
	} {
		x := s
		mod(&x)
		if _, err := d.EnsureRun(x); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s change accepted: %v", name, err)
		}
	}
	// the same task with another request is not the same task
	err := d.AddTasks([]rundb.TaskSpec{{TaskID: "ta", Kind: "answer", Scope: "s", Cell: "raw", QID: "qta", RequestSHA: h("changed"), State: rundb.StateUnrun}})
	if ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("changed request: %v", err)
	}
	if err := d.AddTasks([]rundb.TaskSpec{{TaskID: "ta", Kind: "answer", Scope: "s", Cell: "raw", QID: "qta", RequestSHA: h("ta"), State: rundb.StateUnrun}}); err != nil {
		t.Fatalf("idempotent re-add: %v", err)
	}
	_ = dir
}

func TestG08LeaseHasOneOwner(t *testing.T) {
	d, _ := open(t, spec("s"), 1)
	if err := d.Lease("s", "p1", time.Minute, t0); err != nil {
		t.Fatal(err)
	}
	if err := d.Lease("s", "p2", time.Minute, t0.Add(time.Second)); !errors.Is(err, rundb.ErrLeaseHeld) {
		t.Fatalf("second owner: %v", err)
	}
	if err := d.Lease("s", "p1", time.Minute, t0.Add(time.Second)); err != nil {
		t.Fatalf("owner renews: %v", err)
	}
	if err := d.Lease("s", "p2", time.Minute, t0.Add(2*time.Hour)); err != nil {
		t.Fatalf("expired lease: %v", err)
	}
}

func TestG08ReadOnlyOpenMutatesNothing(t *testing.T) {
	if _, err := rundb.OpenReadOnly(t.TempDir()); err == nil {
		t.Fatal("read-only open of a missing run.db succeeded")
	}
	d, dir := open(t, spec("s"), 1)
	d.Close()
	ro, err := rundb.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.Admit(rundb.AdmitIn{TaskID: "ta", RunnerFP: "fp", ReservePico: 1, Now: t0}); err == nil {
		t.Fatal("read-only handle admitted")
	}
	if _, err := ro.Tasks("s"); err != nil {
		t.Fatal(err)
	}
}

// ---- aggregate ledger ----

func alloc(root, parent string) rundb.Allocation {
	return rundb.Allocation{Scope: "g3-cal-answer", Stage: "answer", CapPico: 3_000_000_000_000, CallsCap: 470,
		Binding: rundb.ExecBinding{CanonicalRoot: root, RunDBID: "run-1", InstanceID: "inst-1", ParentPlanID: h(parent)}}
}

func lines(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ln := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if ln == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("ledger line %q: %v", ln, err)
		}
		out = append(out, m)
	}
	return out
}

const usd40 = 40_000_000_000_000

func TestG09AllocationSealIsIdempotentAndPinsOneRoot(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	a := alloc("/runs/A", "plan-1")
	id1, err := rundb.SealAllocation(ledger, a, usd40, t0)
	if err != nil || id1 == "" || id1 != a.ID() {
		t.Fatalf("seal %q %v", id1, err)
	}
	id2, err := rundb.SealAllocation(ledger, a, usd40, t0.Add(time.Hour)) // crash-retry: same binding
	if err != nil || id2 != id1 {
		t.Fatalf("repeat seal %q %v", id2, err)
	}
	ls := lines(t, ledger)
	if len(ls) != 1 || ls[0]["kind"] != "allocation" || ls[0]["allocation_id"] != id1 {
		t.Fatalf("repeat seal duplicated or mislabeled: %v", ls)
	}
	// the same scope+stage in another root (or another parent plan) is a second admission store
	for name, b := range map[string]rundb.Allocation{"other root": alloc("/runs/B", "plan-1"), "other plan": alloc("/runs/A", "plan-2")} {
		if _, err := rundb.SealAllocation(ledger, b, usd40, t0); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(lines(t, ledger)) != 1 {
		t.Fatal("refused seals wrote lines")
	}
}

func TestG09ClosedAllocationCannotReopenElsewhere(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	a := alloc("/runs/A", "plan-1")
	id, err := rundb.SealAllocation(ledger, a, usd40, t0)
	if err != nil {
		t.Fatal(err)
	}
	sr := rundb.SettleResult{AllocationID: id, Exposure: rundb.Exposure{SettledPico: 5, UnknownReservePico: 7}, ReleasedPico: 9, Newly: true}
	if err := rundb.SettleAllocation(ledger, sr, "rep-sha", t0); err != nil {
		t.Fatal(err)
	}
	if err := rundb.SettleAllocation(ledger, sr, "rep-sha", t0.Add(time.Hour)); err != nil {
		t.Fatalf("settle twice: %v", err)
	}
	ls := lines(t, ledger)
	if len(ls) != 2 || ls[1]["kind"] != "settlement" || ls[1]["allocation_id"] != id {
		t.Fatalf("settlement lines: %v", ls)
	}
	if _, err := rundb.SealAllocation(ledger, alloc("/runs/B", "plan-1"), usd40, t0); ident.CodeOf(err) != ident.CodeIdentityDrift {
		t.Fatalf("closed allocation reopened in another root: %v", err)
	}
	if err := rundb.SettleAllocation(ledger, rundb.SettleResult{AllocationID: "nope"}, "r", t0); err == nil {
		t.Fatal("settlement of an unknown allocation")
	}
}

func TestG09TotalCapAcrossAllocations(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	first := alloc("/runs/A", "plan-1")
	first.CapPico = 30_000_000_000_000
	if _, err := rundb.SealAllocation(ledger, first, usd40, t0); err != nil {
		t.Fatal(err)
	}
	second := rundb.Allocation{Scope: "g3-cal-judge", Stage: "judge", CapPico: 11_000_000_000_000, CallsCap: 705,
		Binding: rundb.ExecBinding{CanonicalRoot: "/runs/A", RunDBID: "run-1", InstanceID: "inst-1", ParentPlanID: h("plan-1")}}
	if _, err := rundb.SealAllocation(ledger, second, usd40, t0); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("over the $40 total: %v", err)
	}
	second.CapPico = 10_000_000_000_000
	if _, err := rundb.SealAllocation(ledger, second, usd40, t0); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines(t, ledger) {
		if l["kind"] != "allocation" && l["kind"] != "settlement" {
			t.Fatalf("aggregate ledger got kind %v", l["kind"])
		}
	}
}

func TestG09LedgerSchemaMismatchIsRefused(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	if err := os.WriteFile(ledger, []byte("{\"schema\":\"e1-ledger/1\",\"kind\":\"reserve\",\"amount_usd\":\"1\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(ledger)
	if _, err := rundb.SealAllocation(ledger, alloc("/runs/A", "plan-1"), usd40, t0); ident.CodeOf(err) != ident.CodeLedgerSchema {
		t.Fatalf("foreign reservation line accepted: %v", err)
	}
	if after, _ := os.ReadFile(ledger); !bytes.Equal(before, after) {
		t.Fatal("ledger modified on schema mismatch")
	}
}

// legacyStage mirrors the shape of the four existing per-stage lines of the real aggregate
// ledger (kind-less); the real file is never read by tests.
const legacyStage = `{"ts":"2026-11-10T07:44:01Z","stage":"g3-dev-terra","profile":"terra-high","ledger_id":"g3-dev-terra","job_id":"xjob_1","usd":"1.4492452","unknown_reserve_usd":"0.11072","open_reserve_usd":"0","unknown_attempts":1,"report_sha256":"c902","status":"holes","windows":79,"holes":26}
{"ts":"2026-11-10T09:08:07Z","stage":"g3-dev-luna-r2","profile":"luna-high","ledger_id":"g3-dev-luna-r2","job_id":"xjob_2","usd":"0.31514793","unknown_reserve_usd":"0","open_reserve_usd":"0","unknown_attempts":0,"report_sha256":"b2ef","status":"holes","windows":134,"holes":1}
`

func TestR5LegacyStageLinesStayCompatibleAndCount(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	os.WriteFile(ledger, []byte(legacyStage), 0o600)
	a := alloc("/runs/A", "plan-1")
	a.CapPico = 38_000_000_000_000 // 40 - 1.45 - 0.11 - 0.32 = 38.12: fits; 39 would not
	if _, err := rundb.SealAllocation(ledger, a, usd40, t0); err != nil {
		t.Fatalf("legacy ledger refused: %v", err)
	}
	b := alloc("/runs/A", "plan-1")
	b.Scope, b.CapPico = "other", 1_000_000_000_000
	if _, err := rundb.SealAllocation(ledger, b, usd40, t0); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("legacy spend not counted: %v", err)
	}
}

func TestR5MalformedAggregateLinesAreRefused(t *testing.T) {
	good := `{"stage":"s","usd":"1","unknown_reserve_usd":"0","open_reserve_usd":"0"}`
	alloc1 := `{"kind":"allocation","allocation_id":"a1","budget_scope":"x","stage":"y","cap_usd":"1","calls_cap":1,"parent_plan_id":"p","canonical_root":"/r","run_db_id":"d","instance_id":"i"}`
	for name, raw := range map[string]string{
		"kind number": `{"kind":42,"usd":"0"}`, "kind null": `{"kind":null,"usd":"0"}`, "kind unknown": `{"kind":"reserve"}`,
		"alloc no amount": `{"kind":"allocation","allocation_id":"other","budget_scope":"other","stage":"answer"}`,
		"duplicate key":   `{"usd":"40","usd":"0"}`, "legacy no usd": `{"stage":"s"}`, "legacy no stage": `{"usd":"1","unknown_reserve_usd":"0","open_reserve_usd":"0"}`,
		"legacy bad amount": `{"stage":"s","usd":"-1","unknown_reserve_usd":"0","open_reserve_usd":"0"}`, "not an object": `[1]`, "bare string": `"x"`,
		"duplicate allocation": alloc1 + "\n" + alloc1,
		"settlement orphan":    `{"kind":"settlement","allocation_id":"zz","usd":"0","unknown_reserve_usd":"0","open_reserve_usd":"0"}`,
		"overflow":             `{"stage":"s","usd":"9000000","unknown_reserve_usd":"0","open_reserve_usd":"0"}`,
	} {
		path := filepath.Join(t.TempDir(), "ledger.jsonl")
		os.WriteFile(path, []byte(good+"\n"+raw+"\n"), 0o600)
		before, _ := os.ReadFile(path)
		_, err := rundb.SealAllocation(path, alloc("/runs/N", "p"), usd40, t0)
		if ident.CodeOf(err) != ident.CodeLedgerSchema && ident.CodeOf(err) != ident.CodeBudget {
			t.Errorf("%s accepted: %v", name, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("%s: ledger appended on refusal", name)
		}
	}
}

func TestR1VerifyAllocation(t *testing.T) {
	ledger := filepath.Join(t.TempDir(), "ledger.jsonl")
	a := alloc("/runs/A", "plan-1")
	if err := rundb.VerifyAllocation(ledger, a); ident.CodeOf(err) != ident.CodeBudget {
		t.Fatalf("missing allocation: %v", err)
	}
	if _, err := rundb.SealAllocation(ledger, a, usd40, t0); err != nil {
		t.Fatal(err)
	}
	if err := rundb.VerifyAllocation(ledger, a); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*rundb.Allocation){"root": func(x *rundb.Allocation) { x.Binding.CanonicalRoot = "/runs/B" },
		"instance": func(x *rundb.Allocation) { x.Binding.InstanceID = "other" }, "db": func(x *rundb.Allocation) { x.Binding.RunDBID = "other" }} {
		x := a
		mod(&x)
		if err := rundb.VerifyAllocation(ledger, x); ident.CodeOf(err) != ident.CodeIdentityDrift {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := rundb.VerifyAllocation("", a); err == nil {
		t.Error("empty ledger path")
	}
}
