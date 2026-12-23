package sqlite

// ID -> test name (RFC-014 P2.1 acceptance pack, vectors J01-J18):
//
//	J01 TestJ01UpgradeV5PopulatedToV6            (+ existing TestUpgradeVersionOneTwo*, migrate005_test.go)
//	J02 TestJ02ForeignIdentitiesDeniedBeforeEffects, TestJ02TwoJobsShareOneWork
//	J03 TestJ03ConcurrentClaimOneWinner
//	J04 TestJ04AdmitRollbackAndLostReply
//	J05 TestJ05SharedLedgerCapAtomic, TestJ05LedgerPolicyPinAndCapConventions
//	J06 TestJ06SettleAndUnknownAccounting
//	J07 TestJ07FinishIdempotentAndBoundedRetry
//	J08 TestJ08LostClaimLateResultAccountedOnce, TestJ08ReopenWithLiveLeaseTakesNothing
//	J09 TestJ09DanglingIntentBecomesUnknown, TestJ09NonOkResultsNeverSelected
//	J10 TestJ10OneSelectedPerEpoch, TestJ10InvalidSelectRefused
//	J11 TestJ11AcceptedThenReclaimWithoutRunner, TestJ11SelectLostReply
//	J12 TestJ12NewEpochLeavesOldEpochUntouched
//	J13 TestJ13PutArtifactStableAndStrict
//	J14 TestJ14ReadAuthorizationAllRoots
//	J15 TestJ15DeleteSourceTombstonesDerived
//	J16 TestJ16ConcurrentDeleteAndPutSelect
//	J17 TestJ17ReconcileLedger
//	J18 TestJ18ObservedProgressAndHoles
//	contract: TestNoApplyStateWriterInJobsCore (decisions §3)
//	existing P2.0 coverage reused: model.BudgetLimits.Admit unit tests (model/extraction_test.go),
//	  storage import-graph test (storage/extraction_contracts_test.go).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/internal/storage/blobfs"
	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// ---------------------------------------------------------------- J01

func TestJ01UpgradeV5PopulatedToV6(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "r1", model.StatusActive, span("a/e1", 0, 10))
	r1 := mustRemember(t, f, w)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s = nil
	// Make the file a populated v5 database: 006 only adds tables, so dropping them and
	// resetting user_version is an exact v5 image.
	rawDB := openRaw(t, f.root)
	rows, err := rawDB.Query("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'extraction_%'")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	if migrations.Version < 6 || len(names) == 0 {
		t.Fatalf("migration 006 is not registered: version=%d extraction tables=%v", migrations.Version, names)
	}
	for _, n := range names {
		if _, err := rawDB.Exec("DROP TABLE " + n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB.Exec(withoutEvidenceReuse(t) + "PRAGMA user_version=5"); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()
	for round := 0; round < 2; round++ {
		f.open()
		var v int
		if err := f.s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != migrations.Version {
			t.Fatalf("round %d: version %d %v", round, v, err)
		}
		r2 := mustRemember(t, f, w)
		if !r2.Replayed || r2.Ref != r1.Ref {
			t.Fatalf("round %d: old Remember replay differs: %+v vs %+v", round, r2, r1)
		}
		for _, n := range names {
			if c := (&jfx{fx: f, t: t}).count("SELECT count(*) FROM " + n); c != 0 {
				t.Fatalf("round %d: table %s not empty (%d)", round, n, c)
			}
		}
		if err := f.s.Close(); err != nil {
			t.Fatal(err)
		}
		f.s = nil
	}
	f.open()
}

// ---------------------------------------------------------------- J02

func TestJ02ForeignIdentitiesDeniedBeforeEffects(t *testing.T) {
	j := newJFX(t)
	rec := j.job(j.s, pa, "L-j02", subBudget(10, 3))
	we := j.work(j.s, pa, rec, 1)
	effects := func() (int, int, int) {
		return j.count("SELECT count(*) FROM extraction_attempts"), j.count("SELECT count(*) FROM extraction_ledger"), int(j.count("SELECT coalesce(max(claim_seq),0) FROM extraction_epochs"))
	}
	// Foreign principal and foreign space know every ID.
	_, err := j.claim(j.s, pb, rec, we, "x1", 0)
	wantReason(t, err, model.ErrDenied, "")
	if _, _, err := j.s.EnsureWork(j.ctx, pb, rec.ID, wspec(rec, 2)); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign EnsureWork: %v", err)
	}
	if _, err := j.s.AcquireProcessingLease(j.ctx, pb, rec.ID, "thief", time.Hour); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign lease: %v", err)
	}
	// Spoofed principal / foreign space in the spec.
	spoof := jspec(pa, "L-spoof", subBudget(5, 2))
	spoof.Principal = "pb"
	if _, err := j.s.CreateJob(j.ctx, pa, spoof); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("spoofed principal: %v", err)
	}
	foreign := jspec(pa, "L-spoof", subBudget(5, 2))
	foreign.SpaceID = "b"
	if _, err := j.s.CreateJob(j.ctx, pa, foreign); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign space: %v", err)
	}
	// Work specs with another principal / space / config.
	bad := wspec(rec, 3)
	bad.Principal = "pb"
	bad.WorkKey = model.WorkKey(bad.SpaceID, "pb", bad.ConversationID, bad.WindowKey, bad.ConfigID)
	if _, _, err := j.s.EnsureWork(j.ctx, pa, rec.ID, bad); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("other principal's work: %v", err)
	}
	otherCfg := testConfig("other")
	cw := wspec(rec, 4)
	cw.ConfigID = otherCfg.ID()
	cw.WorkKey = model.WorkKey(cw.SpaceID, cw.Principal, cw.ConversationID, cw.WindowKey, cw.ConfigID)
	_, _, err = j.s.EnsureWork(j.ctx, pa, rec.ID, cw)
	wantReason(t, err, model.ErrConflict, model.ReasonConfigMismatch)
	// A work never ensured by this job cannot be claimed by it.
	other := j.job(j.s, pa, "L-j02", subBudget(10, 3))
	if _, err := j.claim(j.s, pa, other, we, "x2", 0); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("claim of a work outside the job: %v", err)
	}
	if a, l, c := effects(); a != 0 || l != 0 || c != 0 {
		t.Fatalf("effects before any legitimate admission: attempts=%d ledger=%d claim=%d", a, l, c)
	}
	// Fingerprint mismatch on resume: no reserve is taken.
	j.mustClaim(j.s, pa, rec, we, "a1", 0)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "a1", Status: "failed", ErrorCode: "boom"}, 1); err != nil {
		t.Fatal(err)
	}
	req := j.admitReq(rec, we, "a2", 0)
	req.Fingerprint = "fp-2"
	_, err = j.s.AdmitAndClaimFenced(j.ctx, pa, processingFence(t, j.s, rec.ID), req)
	wantReason(t, err, model.ErrConflict, model.ReasonFingerprintMismatch)
	if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
		t.Fatalf("attempts %d after fingerprint mismatch", n)
	}
}

func TestJ02TwoJobsShareOneWork(t *testing.T) {
	j := newJFX(t)
	r1 := j.job(j.s, pa, "L-share", subBudget(10, 3))
	r2 := j.job(j.s, pa, "L-share", subBudget(10, 3))
	w1, reused1, err := j.s.EnsureWork(j.ctx, pa, r1.ID, wspec(r1, 1))
	if err != nil || reused1 {
		t.Fatalf("first ensure: %+v %v %v", w1, reused1, err)
	}
	w2, reused2, err := j.s.EnsureWork(j.ctx, pa, r2.ID, wspec(r2, 1))
	if err != nil || !reused2 || w2.WorkKey != w1.WorkKey {
		t.Fatalf("second ensure: %+v %v %v", w2, reused2, err)
	}
	if n := j.count("SELECT count(*) FROM extraction_work"); n != 1 {
		t.Fatalf("works %d", n)
	}
	if n := j.count("SELECT count(*) FROM extraction_tasks"); n != 2 {
		t.Fatalf("tasks %d", n)
	}
}

// ---------------------------------------------------------------- J03

func TestJ03ConcurrentClaimOneWinner(t *testing.T) {
	j := newJFX(t)
	h2 := j.handle()
	b := metBudget(1000, 5)
	r1 := j.job(j.s, pa, "L-j03", b)
	r2 := j.job(h2, pa, "L-j03", b)
	we := j.work(j.s, pa, r1, 1)
	j.work(h2, pa, r2, 1)
	var c1, c2 model.Claim
	errs := race(
		func() (err error) { c1, err = j.claim(j.s, pa, r1, we, "att-1", 100); return },
		func() (err error) { c2, err = j.claim(h2, pa, r2, we, "att-2", 100); return },
	)
	wins := 0
	for _, e := range errs {
		if e == nil {
			wins++
		} else {
			wantReason(t, e, model.ErrConflict, model.ReasonClaimHeld)
		}
	}
	if wins != 1 {
		t.Fatalf("winners %d: %v", wins, errs)
	}
	if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
		t.Fatalf("attempts %d", n)
	}
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE kind='reserve'"); n != 1 {
		t.Fatalf("reserves %d", n)
	}
	if seq := j.count("SELECT claim_seq FROM extraction_epochs"); seq != 1 {
		t.Fatalf("claim_seq %d", seq)
	}
	win, winID, winRec, winH := c1, "att-1", r1, j.s
	if errs[0] != nil {
		win, winID, winRec, winH = c2, "att-2", r2, h2
	}
	// Exact repeat of the winning AttemptID: same claim, no second reserve.
	again, err := j.claim(winH, pa, winRec, we, winID, 100)
	if err != nil || again.Token != win.Token || again.Attempt.ID != winID {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE kind='reserve'"); n != 1 {
		t.Fatalf("reserves after replay %d", n)
	}
	// A different payload under the same AttemptID is a conflict.
	_, err = j.claim(winH, pa, winRec, we, winID, 77)
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
}

// ---------------------------------------------------------------- J04

func TestJ04AdmitRollbackAndLostReply(t *testing.T) {
	j := newJFX(t)
	rec := j.job(j.s, pa, "L-j04", metBudget(1000, 5))
	we := j.work(j.s, pa, rec, 1)
	j.s.faultBeforeCommit = func(op string) error {
		if op == "admit" {
			return errBoom
		}
		return nil
	}
	if _, err := j.claim(j.s, pa, rec, we, "att-1", 100); err == nil {
		t.Fatal("fault before commit was swallowed")
	}
	j.s.faultBeforeCommit = nil
	for _, q := range []string{"SELECT count(*) FROM extraction_attempts", "SELECT count(*) FROM extraction_ledger", "SELECT claim_seq FROM extraction_epochs",
		"SELECT length(guard_sha) FROM extraction_epochs", "SELECT count(*) FROM extraction_epochs WHERE claim_attempt_id IS NOT NULL"} {
		if n := j.count(q); n != 0 {
			t.Fatalf("partial effect after rollback: %s = %d", q, n)
		}
	}
	// Commit with a lost reply.
	j.s.faultAfterCommit = func(op string) error {
		if op == "admit" {
			return errBoom
		}
		return nil
	}
	if _, err := j.claim(j.s, pa, rec, we, "att-1", 100); err == nil {
		t.Fatal("lost reply not reported")
	}
	j.s.faultAfterCommit = nil
	guard := j.str("SELECT guard_sha FROM extraction_epochs")
	if j.count("SELECT count(*) FROM extraction_attempts") != 1 || j.count("SELECT count(*) FROM extraction_ledger WHERE kind='reserve'") != 1 || guard == "" || j.count("SELECT claim_seq FROM extraction_epochs") != 1 {
		t.Fatal("committed state incomplete")
	}
	j.reopen()
	again, err := j.claim(j.s, pa, rec, we, "att-1", 100)
	if err != nil || again.Token != 1 {
		t.Fatalf("retry after reopen: %+v %v", again, err)
	}
	if j.count("SELECT count(*) FROM extraction_ledger") != 1 || j.str("SELECT guard_sha FROM extraction_epochs") != guard || j.count("SELECT claim_seq FROM extraction_epochs") != 1 {
		t.Fatal("retry duplicated or re-captured state")
	}
	if lt := totals(t, j, j.s, pa, "L-j04"); lt.OpenReservedPico != 100 {
		t.Fatalf("totals %+v", lt)
	}
}

// ---------------------------------------------------------------- J05

func TestJ05SharedLedgerCapAtomic(t *testing.T) {
	for _, mode := range []string{"metered", "subscription"} {
		t.Run(mode, func(t *testing.T) {
			j := newJFX(t)
			h2 := j.handle()
			b, reserve := metBudget(100, 3), int64(60)
			if mode == "subscription" {
				b, reserve = subBudget(1, 3), 0
			}
			r1 := j.job(j.s, pa, "L-j05", b)
			r2 := j.job(h2, pa, "L-j05", b)
			w1 := j.work(j.s, pa, r1, 1)
			w2 := j.work(h2, pa, r2, 2)
			errs := race(
				func() error { _, err := j.claim(j.s, pa, r1, w1, "att-1", reserve); return err },
				func() error { _, err := j.claim(h2, pa, r2, w2, "att-2", reserve); return err },
			)
			wins := 0
			for _, e := range errs {
				if e == nil {
					wins++
				} else {
					wantReason(t, e, model.ErrConflict, model.ReasonBudgetExhausted)
				}
			}
			if wins != 1 || j.count("SELECT count(*) FROM extraction_attempts") != 1 {
				t.Fatalf("admissions %d: %v", wins, errs)
			}
			// A new job and a reopen do not reset the ledger.
			j.reopen()
			r3 := j.job(j.s, pa, "L-j05", b)
			w3 := j.work(j.s, pa, r3, 3)
			_, err := j.claim(j.s, pa, r3, w3, "att-3", reserve)
			wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)
		})
	}
}

func TestJ05LedgerPolicyPinAndCapConventions(t *testing.T) {
	j := newJFX(t)
	j.job(j.s, pa, "L-pin", metBudget(100, 3))
	for name, mutate := range map[string]func(*model.JobSpec){
		"higher cap":     func(s *model.JobSpec) { s.Budget.MaxMeteredPico = model.Cap(1_000_000) },
		"per-work cap":   func(s *model.JobSpec) { s.Budget.MaxCallsPerWork = 9 },
		"unknown cap":    func(s *model.JobSpec) { s.Budget.MaxUnknownAttempts = model.Cap(5) },
		"price table":    func(s *model.JobSpec) { s.PriceTableID = "other-prices" },
		"mode":           func(s *model.JobSpec) { *s = jspec(pa, "L-pin", subBudget(5, 3)) },
		"principal swap": nil,
	} {
		if mutate == nil {
			continue
		}
		spec := jspec(pa, "L-pin", metBudget(100, 3))
		mutate(&spec)
		_, err := j.s.CreateJob(j.ctx, pa, spec)
		wantReason(t, err, model.ErrConflict, model.ReasonLedgerPolicyMismatch)
		_ = name
	}
	// Another principal cannot join the ledger either.
	if _, err := j.s.CreateJob(j.ctx, pb, jspec(pb, "L-pin", metBudget(100, 3))); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign ledger: %v", err)
	}
	// The identical policy joins.
	j.job(j.s, pa, "L-pin", metBudget(100, 3))
	// Conventions: absent cap = unlimited; zero/negative/unsupported = budget_invalid.
	c := model.Cap
	bad := map[string]model.BudgetLimits{
		"metered no usd cap":           {Mode: model.BudgetMetered, MaxCallsPerWork: 2},
		"subscription no call cap":     {Mode: model.BudgetSubscription, MaxCallsPerWork: 2},
		"no per-work cap":              {Mode: model.BudgetSubscription, MaxCalls: c(3)},
		"zero per-work cap":            {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxCallsPerWork: 0},
		"negative per-work cap":        {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxCallsPerWork: -1},
		"zero call cap":                {Mode: model.BudgetSubscription, MaxCalls: c(0), MaxCallsPerWork: 2},
		"negative call cap":            {Mode: model.BudgetSubscription, MaxCalls: c(-1), MaxCallsPerWork: 2},
		"zero usd cap":                 {Mode: model.BudgetMetered, MaxMeteredPico: c(0), MaxCallsPerWork: 2},
		"negative usd cap":             {Mode: model.BudgetMetered, MaxMeteredPico: c(-5), MaxCallsPerWork: 2},
		"zero unknown cap":             {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxCallsPerWork: 2, MaxUnknownAttempts: c(0)},
		"negative unknown cap":         {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxCallsPerWork: 2, MaxUnknownAttempts: c(-1)},
		"usd cap in subscription":      {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxMeteredPico: c(5), MaxCallsPerWork: 2},
		"zero usd cap in subscription": {Mode: model.BudgetSubscription, MaxCalls: c(3), MaxMeteredPico: c(0), MaxCallsPerWork: 2},
		"call cap in metered":          {Mode: model.BudgetMetered, MaxMeteredPico: c(5), MaxCalls: c(3), MaxCallsPerWork: 2},
		"unknown mode":                 {Mode: "mystery", MaxCalls: c(3), MaxCallsPerWork: 2},
	}
	for name, b := range bad {
		spec := jspec(pa, "L-bad-"+strings.ReplaceAll(name, " ", "-"), b)
		spec.PriceTableID = "price-table-1"
		_, err := j.s.CreateJob(j.ctx, pa, spec)
		if !errors.Is(err, model.ErrInvalid) || model.ReasonOf(err) != model.ReasonBudgetInvalid {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if n := j.count("SELECT count(*) FROM extraction_ledgers WHERE ledger_id LIKE 'L-bad-%'"); n != 0 {
		t.Fatalf("invalid budgets pinned %d ledgers", n)
	}
}

// ---------------------------------------------------------------- J06

func TestJ06SettleAndUnknownAccounting(t *testing.T) {
	j := newJFX(t)
	// known settle releases only its own reserve
	r := j.job(j.s, pa, "L-known", metBudget(100, 3))
	w1, w2 := j.work(j.s, pa, r, 1), j.work(j.s, pa, r, 2)
	j.mustClaim(j.s, pa, r, w1, "k1", 60)
	if err := j.s.FinishAttempt(j.ctx, pa, costResult("k1", "failed", 20), 1); err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-known"); lt.MeteredPicoUSD != 20 || lt.OpenReservedPico != 0 || lt.UnknownReservedPico != 0 {
		t.Fatalf("after settle %+v", lt)
	}
	j.mustClaim(j.s, pa, r, w2, "k2", 50) // 20 + 50 <= 100
	// unknown keeps its reserve
	u := j.job(j.s, pa, "L-unk", metBudget(100, 3))
	u1, u2 := j.work(j.s, pa, u, 3), j.work(j.s, pa, u, 4)
	j.mustClaim(j.s, pa, u, u1, "u1", 60)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "u1", Status: "unknown", ErrorCode: "lost"}, 1); err != nil {
		t.Fatal(err)
	}
	lt := totals(t, j, j.s, pa, "L-unk")
	if lt.UnknownReservedPico != 60 || lt.UnknownAttempts != 1 || lt.OpenReservedPico != 0 || lt.MeteredPicoUSD != 0 {
		t.Fatalf("after unknown %+v", lt)
	}
	_, err := j.claim(j.s, pa, u, u2, "u2", 50)
	wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)
	// metered result without a known cost is unknown, not zero
	m := j.job(j.s, pa, "L-nocost", metBudget(100, 3))
	m1 := j.work(j.s, pa, m, 5)
	j.mustClaim(j.s, pa, m, m1, "m1", 30)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "m1", Status: "failed"}, 1); err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-nocost"); lt.UnknownReservedPico != 30 || lt.UnknownAttempts != 1 || lt.MeteredPicoUSD != 0 {
		t.Fatalf("metered without cost %+v", lt)
	}
	// unpriceable / hostile reserves never admit
	h := j.job(j.s, pa, "L-hostile", metBudget(100, 9))
	h1 := j.work(j.s, pa, h, 6)
	for name, reserve := range map[string]int64{"zero": 0, "negative": -5, "overflow": 1<<63 - 1} {
		_, err := j.claim(j.s, pa, h, h1, "h-"+name, reserve)
		if !errors.Is(err, model.ErrConflict) || (model.ReasonOf(err) != model.ReasonBudgetUnknown && model.ReasonOf(err) != model.ReasonBudgetExhausted) {
			t.Fatalf("%s reserve admitted or wrong code: %v", name, err)
		}
	}
	if n := j.count("SELECT count(*) FROM extraction_attempts WHERE job_id=?", h.ID); n != 0 {
		t.Fatalf("hostile reserves left %d attempts", n)
	}
	// subscription: reserve -> settle is one call; unknown keeps the call
	s := j.job(j.s, pa, "L-sub", subBudget(2, 3))
	s1, s2, s3 := j.work(j.s, pa, s, 7), j.work(j.s, pa, s, 8), j.work(j.s, pa, s, 9)
	j.mustClaim(j.s, pa, s, s1, "s1", 0)
	if lt := totals(t, j, j.s, pa, "L-sub"); lt.SubscriptionCalls != 1 {
		t.Fatalf("reserve %+v", lt)
	}
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "s1", Status: "failed"}, 1); err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-sub"); lt.SubscriptionCalls != 1 {
		t.Fatalf("settle %+v", lt)
	}
	j.mustClaim(j.s, pa, s, s2, "s2", 0)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "s2", Status: "unknown"}, 1); err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-sub"); lt.SubscriptionCalls != 2 || lt.UnknownAttempts != 1 {
		t.Fatalf("unknown %+v", lt)
	}
	_, err = j.claim(j.s, pa, s, s3, "s3", 0)
	wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)
}

// ---------------------------------------------------------------- J07

func TestJ07FinishIdempotentAndBoundedRetry(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j07", metBudget(10_000, 2))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 100)
	res := costResult("a1", "failed", 20)
	for i := 0; i < 2; i++ {
		if err := j.s.FinishAttempt(j.ctx, pa, res, 1); err != nil {
			t.Fatalf("finish #%d: %v", i, err)
		}
	}
	if lt := totals(t, j, j.s, pa, "L-j07"); lt.MeteredPicoUSD != 20 || j.count("SELECT count(*) FROM extraction_ledger WHERE kind='settle'") != 1 {
		t.Fatalf("double accounting %+v", lt)
	}
	err := j.s.FinishAttempt(j.ctx, pa, costResult("a1", "failed", 30), 1)
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
	err = j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "a1", Status: "unknown"}, 1)
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
	// a different output under the same settled ok attempt
	j.mustClaim(j.s, pa, r, we, "a2", 100)
	p1, p2 := []byte(`{"items":[1]}`), []byte(`{"items":[2]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a2", p1, 5), p1, 2); err != nil {
		t.Fatal(err)
	}
	if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a2", p1, 5), p1, 2); err != nil || !out.Replayed || !out.Accepted {
		t.Fatalf("replay %+v %v", out, err)
	}
	_, err = j.s.AcceptAttemptResult(j.ctx, pa, okResult("a2", p2, 5), p2, 2)
	wantReason(t, err, model.ErrConflict, model.ReasonRequestConflict)
	if lt := totals(t, j, j.s, pa, "L-j07"); lt.MeteredPicoUSD != 25 {
		t.Fatalf("metered %+v", lt)
	}
	// the accepted, unselected a2 holds the claim: no new paid attempt, not even by its own job,
	// until the holder explicitly releases it with the current fence
	_, err = j.claim(j.s, pa, r, we, "a3", 100)
	wantReason(t, err, model.ErrConflict, model.ReasonClaimHeld)
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, 2); err != nil {
		t.Fatal(err)
	}
	// MaxCallsPerWork=2 is reached: a third attempt on the same work is refused
	_, err = j.claim(j.s, pa, r, we, "a3", 100)
	wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)

	// retry after unknown is a NEW attempt within the cap; the old reserve stays
	u := j.job(j.s, pa, "L-j07u", metBudget(1000, 3))
	uw := j.work(j.s, pa, u, 10)
	j.mustClaim(j.s, pa, u, uw, "u1", 100)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "u1", Status: "unknown"}, 1); err != nil {
		t.Fatal(err)
	}
	j.mustClaim(j.s, pa, u, uw, "u2", 100)
	lt := totals(t, j, j.s, pa, "L-j07u")
	if lt.UnknownReservedPico != 100 || lt.OpenReservedPico != 100 {
		t.Fatalf("retry totals %+v", lt)
	}
	// unknown-attempt cap
	c := jspec(pa, "L-j07c", metBudget(10_000, 3))
	c.Budget.MaxUnknownAttempts = model.Cap(1)
	cr, err := j.s.CreateJob(j.ctx, pa, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.AcquireProcessingLease(j.ctx, pa, cr.ID, "o", time.Hour); err != nil {
		t.Fatal(err)
	}
	cw1, cw2 := j.work(j.s, pa, cr, 11), j.work(j.s, pa, cr, 12)
	j.mustClaim(j.s, pa, cr, cw1, "c1", 10)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "c1", Status: "unknown"}, 1); err != nil {
		t.Fatal(err)
	}
	_, err = j.claim(j.s, pa, cr, cw2, "c2", 10)
	wantReason(t, err, model.ErrConflict, model.ReasonBudgetExhausted)
}

// ---------------------------------------------------------------- J08

func TestJ08LostClaimLateResultAccountedOnce(t *testing.T) {
	j := newJFX(t)
	h2 := j.handle()
	b := metBudget(10_000, 4)
	rA := j.job(j.s, pa, "L-j08", b)
	rB := j.job(h2, pa, "L-j08", b)
	we := j.work(j.s, pa, rA, 1)
	j.work(h2, pa, rB, 1)
	cA := j.mustClaim(j.s, pa, rA, we, "attA", 40)
	// A is still alive: B cannot take the work.
	if _, err := j.claim(h2, pa, rB, we, "attB", 40); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("live claim stolen: %v", err)
	}
	j.expire(rA.ID)
	cB := j.mustClaim(h2, pa, rB, we, "attB", 40)
	if cB.Token <= cA.Token {
		t.Fatalf("claim seq did not grow: %d -> %d", cA.Token, cB.Token)
	}
	if st := j.str("SELECT status FROM extraction_attempts WHERE id='attA'"); st != "unknown" {
		t.Fatalf("lost attempt status %q", st)
	}
	if lt := totals(t, j, j.s, pa, "L-j08"); lt.UnknownReservedPico != 40 || lt.UnknownAttempts != 1 {
		t.Fatalf("takeover totals %+v", lt)
	}
	// Late result from A: spend accounted once, nothing published, no selection right.
	late := []byte(`{"late":true}`)
	out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("attA", late, 7), late, cA.Token)
	if err != nil || out.Accepted || out.Disposition != model.ReasonLateUnselected {
		t.Fatalf("late accept: %+v %v", out, err)
	}
	again, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("attA", late, 7), late, cA.Token)
	if err != nil || !again.Replayed {
		t.Fatalf("late replay: %+v %v", again, err)
	}
	lt := totals(t, j, j.s, pa, "L-j08")
	if lt.MeteredPicoUSD != 7 || lt.UnknownReservedPico != 40 {
		t.Fatalf("late accounting %+v (spend once; unknown reserve not released by late usage)", lt)
	}
	if n := j.count("SELECT count(*) FROM extraction_artifacts"); n != 0 {
		t.Fatalf("late result published %d bodies", n)
	}
	_, err = j.s.SelectOutput(j.ctx, pa, we, "attA", shaOf(late), cA.Token)
	wantReason(t, err, model.ErrStale, model.ReasonFenceLost)
	if j.str("SELECT selected_attempt_id FROM extraction_epochs") != "" {
		t.Fatal("stale attempt selected")
	}
	// B proceeds normally.
	pb2 := []byte(`{"b":true}`)
	if out, err := h2.AcceptAttemptResult(j.ctx, pa, okResult("attB", pb2, 9), pb2, cB.Token); err != nil || !out.Accepted {
		t.Fatalf("B accept %+v %v", out, err)
	}
	if sel, err := h2.SelectOutput(j.ctx, pa, we, "attB", shaOf(pb2), cB.Token); err != nil || !sel {
		t.Fatalf("B select %v %v", sel, err)
	}
}

func TestJ08ReopenWithLiveLeaseTakesNothing(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j08b", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 40)
	j.reopen()
	h2 := j.handle()
	if n, err := h2.RecoverExpired(j.ctx, pa); err != nil || n != 0 {
		t.Fatalf("second handle recovered %d: %v", n, err)
	}
	if n, err := j.s.RecoverExpired(j.ctx, pa); err != nil || n != 0 {
		t.Fatalf("recover %d: %v", n, err)
	}
	if st := j.str("SELECT status FROM extraction_attempts"); st != "intent" {
		t.Fatalf("live attempt declared %q", st)
	}
	if lt := totals(t, j, j.s, pa, "L-j08b"); lt.UnknownAttempts != 0 || lt.OpenReservedPico != 40 {
		t.Fatalf("totals %+v", lt)
	}
	r2 := j.job(h2, pa, "L-j08b", metBudget(10_000, 4))
	j.work(h2, pa, r2, 1)
	if _, err := j.claim(h2, pa, r2, we, "a2", 40); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("foreign claim over a live lease: %v", err)
	}
}

// ---------------------------------------------------------------- J09

func TestJ09DanglingIntentBecomesUnknown(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j09", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 55)
	if ids, err := j.s.ListUnfinished(j.ctx, pa, r.ID); err != nil || !reflect.DeepEqual(ids, []string{we.WorkKey}) {
		t.Fatalf("unfinished %v %v", ids, err)
	}
	j.expire(r.ID)
	j.reopen()
	if st := j.str("SELECT status FROM extraction_attempts WHERE id='a1'"); st != "unknown" {
		t.Fatalf("dangling intent %q", st)
	}
	lt := totals(t, j, j.s, pa, "L-j09")
	if lt.UnknownReservedPico != 55 || lt.UnknownAttempts != 1 || lt.OpenReservedPico != 0 || lt.MeteredPicoUSD != 0 {
		t.Fatalf("recovered totals %+v", lt)
	}
	rows := j.count("SELECT count(*) FROM extraction_ledger")
	if n, err := j.s.RecoverExpired(j.ctx, pa); err != nil || n != 0 {
		t.Fatalf("second recovery %d %v", n, err)
	}
	j.reopen()
	if j.count("SELECT count(*) FROM extraction_ledger") != rows {
		t.Fatal("recovery added a second unknown effect")
	}
	wd, err := j.s.LoadWork(j.ctx, pa, we.WorkKey)
	if err != nil || len(wd.Epochs) != 1 || wd.Epochs[0].SelectedAttemptID != "" || wd.Epochs[0].Attempts[0].Status != "unknown" {
		t.Fatalf("LoadWork %+v %v", wd, err)
	}
}

func TestJ09NonOkResultsNeverSelected(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j09b", metBudget(10_000, 4))
	for i, st := range []string{"failed", "cancelled", "unknown"} {
		we := j.work(j.s, pa, r, i+1)
		id := "n-" + st
		j.mustClaim(j.s, pa, r, we, id, 10)
		if err := j.s.FinishAttempt(j.ctx, pa, costResult(id, st, 1), 1); err != nil {
			t.Fatal(err)
		}
		sha := hexSHA("whatever")
		if sel, err := j.s.SelectOutput(j.ctx, pa, we, id, sha, 1); err == nil || sel {
			t.Fatalf("%s selected (%v, %v)", st, sel, err)
		}
		if j.count("SELECT count(*) FROM extraction_epochs WHERE work_key=? AND selected_attempt_id IS NOT NULL", we.WorkKey) != 0 {
			t.Fatalf("%s left a selection", st)
		}
	}
	// ok through the accounting-only method is invalid
	we := j.work(j.s, pa, r, 9)
	j.mustClaim(j.s, pa, r, we, "ok-nopayload", 10)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "ok-nopayload", Status: "ok", OutputSHA: hexSHA("x")}, 1); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("ok without payload: %v", err)
	}
}

// ---------------------------------------------------------------- J10

func TestJ10OneSelectedPerEpoch(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j10", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	p1, p2 := []byte(`{"o":1}`), []byte(`{"o":2}`)
	j.mustClaim(j.s, pa, r, we, "a1", 10)
	if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", p1, 3), p1, 1); err != nil || !out.Accepted {
		t.Fatalf("a1 %+v %v", out, err)
	}
	// a1 is explicitly rejected (current fence) before the retry; without it the retry is refused
	_, err := j.claim(j.s, pa, r, we, "a2", 10)
	wantReason(t, err, model.ErrConflict, model.ReasonClaimHeld)
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, 0); !errors.Is(err, model.ErrStale) {
		t.Fatalf("release with a wrong fence: %v", err)
	}
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, 1); err != nil {
		t.Fatal(err)
	}
	c2 := j.mustClaim(j.s, pa, r, we, "a2", 10)
	if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a2", p2, 4), p2, c2.Token); err != nil || !out.Accepted {
		t.Fatalf("a2 %+v %v", out, err)
	}
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "a2", shaOf(p2), c2.Token); err != nil || !sel {
		t.Fatalf("select a2 %v %v", sel, err)
	}
	// the rejected a1 is never selectable again, with its old fence or any other
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(p1), 1); err == nil || sel {
		t.Fatalf("rejected a1 must not be selected: %v %v", sel, err)
	}
	if got := j.str("SELECT selected_attempt_id FROM extraction_epochs"); got != "a2" {
		t.Fatalf("selected %q", got)
	}
	if d := j.str("SELECT disposition FROM extraction_attempts WHERE id='a1'"); d != string(model.ReasonClaimReleased) {
		t.Fatalf("a1 disposition %q", d)
	}
	if lt := totals(t, j, j.s, pa, "L-j10"); lt.MeteredPicoUSD != 7 {
		t.Fatalf("both spends must count: %+v", lt)
	}
	// same attempt again is an idempotent replay
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "a2", shaOf(p2), c2.Token); err != nil || !sel {
		t.Fatalf("select replay %v %v", sel, err)
	}
}

func TestJ10InvalidSelectRefused(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j10b", metBudget(10_000, 4))
	w1, w2, w3 := j.work(j.s, pa, r, 1), j.work(j.s, pa, r, 2), j.work(j.s, pa, r, 3)
	p1, p2, p3 := []byte(`{"w":1}`), []byte(`{"w":2}`), []byte(`{"w":3}`)
	j.mustClaim(j.s, pa, r, w1, "a1", 10)
	j.mustClaim(j.s, pa, r, w2, "a2", 10)
	j.mustClaim(j.s, pa, r, w3, "a3", 10)
	for _, c := range []struct {
		id string
		p  []byte
		n  int
	}{{"a1", p1, 1}, {"a2", p2, 1}, {"a3", p3, 1}} {
		if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult(c.id, c.p, 1), c.p, model.ClaimToken(c.n)); err != nil {
			t.Fatal(err)
		}
	}
	sel := func(we model.WorkEpoch, id, sha string) error {
		ok, err := j.s.SelectOutput(j.ctx, pa, we, id, sha, 1)
		if ok {
			t.Fatalf("selected despite %v", err)
		}
		return err
	}
	if err := sel(w1, "a2", shaOf(p2)); err == nil { // attempt of another work
		t.Fatal("foreign attempt selected")
	}
	if err := sel(w1, "a1", shaOf(p2)); !errors.Is(err, model.ErrInvalid) { // wrong hash
		t.Fatalf("wrong hash: %v", err)
	}
	if err := sel(w1, "nope", shaOf(p1)); err == nil {
		t.Fatal("unknown attempt selected")
	}
	// missing body
	j.exec("DELETE FROM extraction_artifact_roots WHERE sha256=?", shaOf(p2))
	j.exec("DELETE FROM extraction_artifacts WHERE sha256=?", shaOf(p2))
	if err := sel(w2, "a2", shaOf(p2)); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing body: %v", err)
	}
	// tombstoned body: delete E1 (art1) tombstones every derived body that depends on it
	if _, err := j.s.DeleteArtifact(j.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	if err := sel(w3, "a3", shaOf(p3)); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("tombstoned body: %v", err)
	}
	if j.count("SELECT count(*) FROM extraction_epochs WHERE selected_attempt_id IS NOT NULL") != 0 {
		t.Fatal("a refused select left a selection")
	}
}

// ---------------------------------------------------------------- J11

func TestJ11AcceptedThenReclaimWithoutRunner(t *testing.T) {
	j := newJFX(t)
	h2 := j.handle()
	b := metBudget(10_000, 4)
	r1 := j.job(j.s, pa, "L-j11", b)
	we := j.work(j.s, pa, r1, 1)
	payload := []byte(`{"quote":"E1 recognisable text alpha"}`)
	j.mustClaim(j.s, pa, r1, we, "a1", 10)
	if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 2), payload, 1); err != nil || !out.Accepted {
		t.Fatalf("accept %+v %v", out, err)
	}
	guard := j.str("SELECT guard_sha FROM extraction_epochs")
	// executor dies before Select
	j.expire(r1.ID)
	j.reopen()
	h2 = j.handle()
	r2 := j.job(h2, pa, "L-j11", b)
	j.work(h2, pa, r2, 1)
	if n, _ := h2.RecoverExpired(j.ctx, pa); n != 0 {
		t.Fatalf("accepted result must not be recovered as unknown (%d)", n)
	}
	wd, err := h2.LoadWork(j.ctx, pa, we.WorkKey)
	if err != nil || wd.Epochs[0].Attempts[0].Status != "ok" || !wd.Epochs[0].Attempts[0].Accepted || wd.Epochs[0].SelectedAttemptID != "" {
		t.Fatalf("LoadWork %+v %v", wd, err)
	}
	if ids, err := h2.ListUnfinished(j.ctx, pa, r2.ID); err != nil || !reflect.DeepEqual(ids, []string{we.WorkKey}) {
		t.Fatalf("unfinished %v %v", ids, err)
	}
	// The old holder cannot select any more; a still-live holder cannot be reclaimed.
	tok, err := h2.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h2, r2.ID), we)
	if err != nil || tok <= 1 {
		t.Fatalf("reclaim %d %v", tok, err)
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), 1); !errors.Is(err, model.ErrStale) {
		t.Fatalf("old token still selects: %v", err)
	}
	if sel, err := h2.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), tok); err != nil || !sel {
		t.Fatalf("select after reclaim %v %v", sel, err)
	}
	if j.count("SELECT count(*) FROM extraction_attempts") != 1 || j.count("SELECT count(*) FROM extraction_ledger WHERE kind='reserve'") != 1 || j.count("SELECT count(*) FROM extraction_epochs") != 1 || j.str("SELECT guard_sha FROM extraction_epochs") != guard {
		t.Fatal("reclaim created a provider attempt, reserve, epoch or new guard")
	}
	so, err := h2.LoadSelectedOutput(j.ctx, pa, we)
	if err != nil || string(so.Bytes) != string(payload) || so.OutputSHA256 != shaOf(payload) || so.Epoch != 1 || so.AttemptID != "a1" || so.Verify() != nil {
		t.Fatalf("envelope %+v %v", so, err)
	}
	// reclaim of a live holder is refused
	r3 := j.job(h2, pa, "L-j11b", b)
	we2 := j.work(h2, pa, r3, 2)
	j.mustClaim(h2, pa, r3, we2, "b1", 10)
	p2 := []byte(`{"x":1}`)
	if _, err := h2.AcceptAttemptResult(j.ctx, pa, okResult("b1", p2, 1), p2, 1); err != nil {
		t.Fatal(err)
	}
	r4 := j.job(h2, pa, "L-j11b", b)
	j.work(h2, pa, r4, 2)
	if _, err := h2.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h2, r4.ID), we2); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("live holder reclaimed: %v", err)
	}
	// nothing accepted yet -> nothing to reclaim
	we3 := j.work(h2, pa, r4, 3)
	if _, err := h2.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h2, r4.ID), we3); err == nil {
		t.Fatal("reclaim without an accepted result")
	}
}

func TestJ11SelectLostReply(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j11c", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	payload := []byte(`{"v":1}`)
	j.mustClaim(j.s, pa, r, we, "a1", 10)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 2), payload, 1); err != nil {
		t.Fatal(err)
	}
	j.s.faultAfterCommit = func(op string) error {
		if op == "select" {
			return errBoom
		}
		return nil
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), 1); err == nil {
		t.Fatal("lost reply not reported")
	}
	j.s.faultAfterCommit = nil
	j.reopen()
	so, err := j.s.LoadSelectedOutput(j.ctx, pa, we)
	if err != nil || string(so.Bytes) != string(payload) || so.OutputSHA256 != shaOf(payload) || so.Epoch != 1 {
		t.Fatalf("after reopen %+v %v", so, err)
	}
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), 1); err != nil || !sel {
		t.Fatalf("select replay %v %v", sel, err)
	}
	// no selection may be published before the artifact and its root link are durable
	we2 := j.work(j.s, pa, r, 2)
	p2 := []byte(`{"v":2}`)
	j.mustClaim(j.s, pa, r, we2, "a2", 10)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a2", p2, 2), p2, 1); err != nil {
		t.Fatal(err)
	}
	j.exec("DELETE FROM extraction_artifact_roots WHERE sha256=? AND root_kind='epoch'", shaOf(p2))
	if sel, err := j.s.SelectOutput(j.ctx, pa, we2, "a2", shaOf(p2), 1); err == nil || sel {
		t.Fatalf("selected without root link: %v %v", sel, err)
	}
	if j.count("SELECT count(*) FROM extraction_epochs WHERE work_key=? AND selected_attempt_id IS NOT NULL", we2.WorkKey) != 0 {
		t.Fatal("selection published without a root link")
	}
}

// ---------------------------------------------------------------- J12

func TestJ12NewEpochLeavesOldEpochUntouched(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j12", metBudget(10_000, 6))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 20)
	payload := []byte(`{"e":1}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 3), payload, 1); err != nil {
		t.Fatal(err)
	}
	// the usable accepted a1 blocks a new dispatch until it is explicitly released (current fence)
	if _, err := j.claim(j.s, pa, r, we, "a-dangling", 20); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("dispatch over accepted a1 without release: %v", err)
	}
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, 1); err != nil {
		t.Fatal(err)
	}
	j.mustClaim(j.s, pa, r, we, "a-dangling", 20)
	oldGuard := j.str("SELECT guard_sha FROM extraction_epochs WHERE epoch=1")
	j.expire(r.ID)
	if _, err := j.s.AcquireProcessingLease(j.ctx, pa, r.ID, "again", time.Hour); err != nil {
		t.Fatal(err)
	}
	// seeds and reactivation are deferred: fail closed without mutation
	for _, c := range []struct {
		reason model.ReasonCode
		seed   string
	}{{model.ReasonGuardSourceChanged, hexSHA("seed")}, {model.ReasonReactivated, ""}, {model.ReasonReactivated, hexSHA("seed")}} {
		_, err := j.s.NewEpoch(j.ctx, pa, we.WorkKey, c.reason, c.seed)
		wantReason(t, err, model.ErrConflict, model.ReasonHeldReactivationUnproven)
	}
	if _, err := j.s.NewEpoch(j.ctx, pa, we.WorkKey, "made-up", ""); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad reason: %v", err)
	}
	if _, err := j.s.NewEpoch(j.ctx, pb, we.WorkKey, model.ReasonGuardSourceChanged, ""); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign work: %v", err)
	}
	if j.count("SELECT count(*) FROM extraction_epochs") != 1 {
		t.Fatal("refused NewEpoch mutated state")
	}
	// the live claim of a1-dangling was lost with the lease; explicit retry-stale epoch 2
	e2, err := j.s.NewEpoch(j.ctx, pa, we.WorkKey, model.ReasonGuardSourceChanged, "")
	if err != nil || e2.Epoch != 2 || e2.WorkKey != we.WorkKey {
		t.Fatalf("NewEpoch %+v %v", e2, err)
	}
	if j.str("SELECT guard_sha FROM extraction_epochs WHERE epoch=1") != oldGuard || j.count("SELECT count(*) FROM extraction_epochs WHERE epoch=1 AND selected_attempt_id IS NOT NULL") != 0 {
		t.Fatal("epoch 1 changed")
	}
	if cur := j.count("SELECT current_epoch FROM extraction_work"); cur != 2 {
		t.Fatalf("current epoch %d", cur)
	}
	// epoch-1 actions: spend counted, nothing published, select refused, no new admission
	late := []byte(`{"late":1}`)
	out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a-dangling", late, 5), late, 2)
	if err != nil || out.Accepted || out.Disposition != model.ReasonLateUnselected {
		t.Fatalf("late %+v %v", out, err)
	}
	if lt := totals(t, j, j.s, pa, "L-j12"); lt.MeteredPicoUSD != 8 {
		t.Fatalf("totals %+v", lt)
	}
	_, err = j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), 1)
	wantReason(t, err, model.ErrStale, model.ReasonSupersededEpoch)
	_, err = j.claim(j.s, pa, r, we, "a-epoch1", 20)
	wantReason(t, err, model.ErrStale, model.ReasonSupersededEpoch)
	if n := j.count("SELECT count(*) FROM extraction_attempts WHERE id='a-epoch1'"); n != 0 {
		t.Fatal("epoch-1 admission left an attempt")
	}
}

// ---------------------------------------------------------------- J13

func (j *jfx) outputBlob(rec model.JobRecord, body []byte, deps ...string) model.ArtifactBlob {
	b := model.ArtifactBlob{SHA256: shaOf(body), SpaceID: rec.SpaceID, Principal: rec.Principal, Kind: "output", Body: body}
	for _, d := range deps {
		b.SourceDeps = append(b.SourceDeps, model.ArtifactRoot{Kind: "source_event", ID: d})
	}
	return b
}

func TestJ13PutArtifactStableAndStrict(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j13", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 10)
	root := model.EpochRoot(we)
	body := []byte(`{"cites":["E1","E2"]}`)
	blob := j.outputBlob(r, body, "a/e1", "a/e2")
	if err := j.s.PutArtifact(j.ctx, pa, blob, root); err != nil {
		t.Fatal(err)
	}
	if err := j.s.PutArtifact(j.ctx, pa, blob, root); err != nil {
		t.Fatalf("replay: %v", err)
	}
	depsSHA := j.str("SELECT source_deps_sha FROM extraction_artifacts")
	if depsSHA != blob.SourceDepsSHA256() || j.count("SELECT count(*) FROM extraction_artifact_roots WHERE root_kind='source_event'") != 2 {
		t.Fatal("stored dependency closure is not the full set")
	}
	got, err := j.s.ReadArtifact(j.ctx, pa, blob.SHA256, root)
	if err != nil || string(got) != string(body) {
		t.Fatalf("read %q %v", got, err)
	}
	snapshot := func() string {
		return fmt.Sprint(j.count("SELECT count(*) FROM extraction_artifacts"), j.count("SELECT count(*) FROM extraction_artifact_roots"), j.str("SELECT source_deps_sha FROM extraction_artifacts"))
	}
	before := snapshot()
	wrongSHA := blob
	wrongSHA.SHA256 = hexSHA("not the body")
	if err := j.s.PutArtifact(j.ctx, pa, wrongSHA, root); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("wrong sha: %v", err)
	}
	if err := j.s.PutArtifact(j.ctx, pa, blob, model.ArtifactRoot{Kind: "epoch", ID: hexSHA("elsewhere") + ":1"}); err == nil {
		t.Fatal("unknown root accepted")
	}
	narrow := j.outputBlob(r, body, "a/e1") // same identity, narrowed deps
	if err := j.s.PutArtifact(j.ctx, pa, narrow, root); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("narrowed deps: %v", err)
	}
	other := j.outputBlob(r, []byte(`{"cites":["E1"]}`), "a/e1") // narrowed closure under a fresh sha
	if err := j.s.PutArtifact(j.ctx, pa, other, root); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("closure narrower than the guard: %v", err)
	}
	// foreign root: another principal's epoch
	rb := j.job(j.s, pb, "L-j13b", metBudget(10_000, 4))
	web := j.work(j.s, pb, rb, 1)
	if _, err := j.claim(j.s, pb, rb, web, "b1", 10); err != nil {
		t.Fatal(err)
	}
	if err := j.s.PutArtifact(j.ctx, pa, blob, model.EpochRoot(web)); err == nil {
		t.Fatal("foreign root accepted")
	}
	// unsupported root kinds are deferred, not silently accepted
	if err := j.s.PutArtifact(j.ctx, pa, blob, model.ArtifactRoot{Kind: "apply", ID: hexSHA("ap")}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("apply root: %v", err)
	}
	if snapshot() != before {
		t.Fatal("a refused Put changed the stored artifact")
	}
}

// ---------------------------------------------------------------- J14

func TestJ14ReadAuthorizationAllRoots(t *testing.T) {
	j := newJFX(t)
	revoked := map[string]bool{}
	j.s.Close()
	j.open(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && revoked[r.ObjectID] {
			return errors.New("revoked")
		}
		return nil
	}))
	r := j.job(j.s, pa, "L-j14", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	payload := []byte(`{"cites":"E1 and E2"}`)
	c := j.mustClaim(j.s, pa, r, we, "a1", 10)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 1), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), c.Token); err != nil {
		t.Fatal(err)
	}
	sha := shaOf(payload)
	for _, root := range []model.ArtifactRoot{model.EpochRoot(we), {Kind: "attempt", ID: "a1"}} {
		if b, err := j.s.ReadArtifact(j.ctx, pa, sha, root); err != nil || string(b) != string(payload) {
			t.Fatalf("authorized read via %s: %v", root.Kind, err)
		}
	}
	deny := func(label string, b []byte, err error) {
		t.Helper()
		if !errors.Is(err, model.ErrDenied) || len(b) != 0 {
			t.Fatalf("%s: bytes=%d err=%v", label, len(b), err)
		}
	}
	b, err := j.s.ReadArtifact(j.ctx, pb, sha, model.EpochRoot(we))
	deny("other principal", b, err)
	b, err = j.s.ReadArtifact(j.ctx, model.Auth{Principal: "pa", Spaces: []string{"b"}}, sha, model.EpochRoot(we))
	deny("principal without the space", b, err)
	b, err = j.s.ReadArtifact(j.ctx, pa, sha, model.ArtifactRoot{Kind: "epoch", ID: hexSHA("unrelated") + ":1"})
	deny("unlinked root", b, err)
	b, err = j.s.ReadArtifact(j.ctx, pa, sha, model.ArtifactRoot{Kind: "source_event", ID: "a/e1"})
	deny("source_event as proving root", b, err)
	b, err = j.s.ReadArtifact(j.ctx, pa, hexSHA("bare sha"), model.EpochRoot(we))
	deny("unknown sha", b, err)
	// revoke E1 while E2 stays readable: every path is closed
	revoked["a/e1"] = true
	for _, root := range []model.ArtifactRoot{model.EpochRoot(we), {Kind: "attempt", ID: "a1"}} {
		b, err := j.s.ReadArtifact(j.ctx, pa, sha, root)
		deny("revoked E1 via "+root.Kind, b, err)
	}
	so, err := j.s.LoadSelectedOutput(j.ctx, pa, we)
	if !errors.Is(err, model.ErrDenied) || len(so.Bytes) != 0 {
		t.Fatalf("LoadSelectedOutput under revoked E1: %+v %v", so, err)
	}
	// restoring the right restores access (nothing was cached as a grant or a denial)
	revoked["a/e1"] = false
	if _, err := j.s.ReadArtifact(j.ctx, pa, sha, model.EpochRoot(we)); err != nil {
		t.Fatal(err)
	}
	// a tampered (narrowed) dependency set is refused
	j.exec("DELETE FROM extraction_artifact_roots WHERE root_kind='source_event' AND root_id='a/e1'")
	b, err = j.s.ReadArtifact(j.ctx, pa, sha, model.EpochRoot(we))
	if err == nil || len(b) != 0 {
		t.Fatalf("narrowed stored closure served: %v", err)
	}
}

// ---------------------------------------------------------------- J15

func TestJ15DeleteSourceTombstonesDerived(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j15", metBudget(10_000, 4))
	we := j.work(j.s, pa, r, 1)
	payload := []byte(`{"cites":"E1 recognisable text alpha"}`)
	c := j.mustClaim(j.s, pa, r, we, "a1", 10)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 1), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), c.Token); err != nil {
		t.Fatal(err)
	}
	guardBody := []byte(`{"guard":"E1 and E2"}`)
	if err := j.s.PutArtifact(j.ctx, pa, model.ArtifactBlob{SHA256: shaOf(guardBody), SpaceID: "a", Principal: "pa", Kind: "guard", Body: guardBody,
		SourceDeps: []model.ArtifactRoot{{Kind: "source_event", ID: "a/e1"}, {Kind: "source_event", ID: "a/e2"}}}, model.ArtifactRoot{Kind: "attempt", ID: "a1"}); err != nil {
		t.Fatal(err)
	}
	if err := j.s.PutArtifact(j.ctx, pa, model.ArtifactBlob{SHA256: shaOf(guardBody), SpaceID: "a", Principal: "pa", Kind: "guard", Body: guardBody,
		SourceDeps: []model.ArtifactRoot{{Kind: "source_event", ID: "a/e1"}, {Kind: "source_event", ID: "a/e2"}}}, model.EpochRoot(we)); err != nil {
		t.Fatal(err)
	}
	ledgerBefore := totals(t, j, j.s, pa, "L-j15")
	if _, err := j.s.DeleteArtifact(j.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	check := func(label string) {
		t.Helper()
		for _, root := range []model.ArtifactRoot{model.EpochRoot(we), {Kind: "attempt", ID: "a1"}} { // the E2-bearing paths
			for _, sha := range []string{shaOf(payload), shaOf(guardBody)} {
				if b, err := j.s.ReadArtifact(j.ctx, pa, sha, root); !errors.Is(err, model.ErrDeleted) || len(b) != 0 {
					t.Fatalf("%s: read %s via %s: %d bytes, %v", label, sha[:6], root.Kind, len(b), err)
				}
			}
		}
		if so, err := j.s.LoadSelectedOutput(j.ctx, pa, we); !errors.Is(err, model.ErrDeleted) || len(so.Bytes) != 0 {
			t.Fatalf("%s: selected output %v", label, err)
		}
		if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE body IS NOT NULL"); n != 0 {
			t.Fatalf("%s: %d bodies survive", label, n)
		}
		if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE state='tombstoned' AND size>0"); n != 2 {
			t.Fatalf("%s: hash/size not kept (%d)", label, n)
		}
		if lt := totals(t, j, j.s, pa, "L-j15"); lt != ledgerBefore {
			t.Fatalf("%s: ledger changed %+v", label, lt)
		}
	}
	check("after delete")
	// replay Put / Select / reopen do not revive the body
	blob := j.outputBlob(r, payload, "a/e1", "a/e2")
	if err := j.s.PutArtifact(j.ctx, pa, blob, model.EpochRoot(we)); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("Put over a tombstone: %v", err)
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), c.Token); err == nil {
		t.Fatal("Select over a tombstone succeeded")
	}
	j.reopen()
	check("after reopen")
	// backup taken AFTER the deletion restores no body
	// the fixture's artifact rows are metadata only: give the surviving ones real blob files
	rowsA, err := j.s.db.Query("SELECT id,blob FROM artifacts WHERE deleted=0")
	if err != nil {
		t.Fatal(err)
	}
	type artRef struct{ id, blob string }
	var refs []artRef
	for rowsA.Next() {
		var a artRef
		rowsA.Scan(&a.id, &a.blob)
		refs = append(refs, a)
	}
	rowsA.Close()
	for _, a := range refs {
		data := []byte("blob of " + a.id)
		p := filepath.Join(j.root, "blobs", filepath.FromSlash(a.blob))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		j.exec("UPDATE artifacts SET digest=?,size=? WHERE id=?", shaOf(data), len(data), a.id)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	if err := j.s.Backup(j.ctx, owner, backup); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	if err := Restore(j.ctx, backup, restored, filepath.Join(j.root, "deletions.jsonl")); err != nil {
		t.Fatal(err)
	}
	rb, err := blobfs.New(filepath.Join(restored, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Open(j.ctx, restored, rb)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var live int
	if err := rs.db.QueryRow("SELECT count(*) FROM extraction_artifacts WHERE body IS NOT NULL").Scan(&live); err != nil || live != 0 {
		t.Fatalf("restored bodies %d %v", live, err)
	}
	if b, err := rs.ReadArtifact(j.ctx, pa, shaOf(payload), model.EpochRoot(we)); !errors.Is(err, model.ErrDeleted) || len(b) != 0 {
		t.Fatalf("restored read %v", err)
	}
	// export of the space carries no derived body
	exp := filepath.Join(t.TempDir(), "export")
	if err := j.s.Export(j.ctx, owner, "a", exp); err != nil {
		t.Fatal(err)
	}
	filepath.Walk(exp, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			data, _ := os.ReadFile(p)
			if strings.Contains(string(data), "cites") {
				t.Fatalf("export %s carries deleted text", p)
			}
		}
		return nil
	})
}

// ---------------------------------------------------------------- J16

func TestJ16ConcurrentDeleteAndPutSelect(t *testing.T) {
	for _, op := range []string{"put", "select", "accept"} {
		t.Run(op, func(t *testing.T) {
			j := newJFX(t)
			h2 := j.handle()
			r := j.job(h2, pa, "L-j16", metBudget(10_000, 4))
			we := j.work(h2, pa, r, 1)
			payload := []byte(`{"race":"` + op + `"}`)
			c := j.mustClaim(h2, pa, r, we, "a1", 10)
			var fn func() error
			switch op {
			case "put":
				fn = func() error {
					return h2.PutArtifact(j.ctx, pa, j.outputBlob(r, payload, "a/e1", "a/e2"), model.EpochRoot(we))
				}
			case "accept":
				fn = func() error {
					_, err := h2.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 1), payload, c.Token)
					return err
				}
			case "select":
				if _, err := h2.AcceptAttemptResult(j.ctx, pa, okResult("a1", payload, 1), payload, c.Token); err != nil {
					t.Fatal(err)
				}
				fn = func() error { _, err := h2.SelectOutput(j.ctx, pa, we, "a1", shaOf(payload), c.Token); return err }
			}
			errs := race(fn, func() error { _, err := j.s.DeleteArtifact(j.ctx, owner, "art1"); return err })
			if errs[1] != nil {
				t.Fatalf("delete: %v", errs[1])
			}
			if errs[0] != nil && !errors.Is(errs[0], model.ErrDeleted) {
				t.Fatalf("%s lost the race with an unexpected error: %v", op, errs[0])
			}
			verify := func(label string) {
				t.Helper()
				if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE body IS NOT NULL"); n != 0 {
					t.Fatalf("%s: live derived body after deletion (%d)", label, n)
				}
				if b, err := j.s.ReadArtifact(j.ctx, pa, shaOf(payload), model.EpochRoot(we)); len(b) != 0 || err == nil {
					t.Fatalf("%s: readable (%v)", label, err)
				}
				if so, err := j.s.LoadSelectedOutput(j.ctx, pa, we); len(so.Bytes) != 0 || err == nil {
					t.Fatalf("%s: selected payload readable (%v)", label, err)
				}
			}
			verify("after race")
			j.reopen()
			verify("after reopen")
		})
	}
}

// ---------------------------------------------------------------- J17

func (j *jfx) lastLedgerSeq(attempt string) (kind string, seq int64) {
	j.t.Helper()
	row := j.s.db.QueryRowContext(j.ctx, "SELECT kind,seq FROM extraction_ledger WHERE attempt_id=? AND NOT (kind='settle' AND operation_id='late') ORDER BY seq DESC LIMIT 1", attempt)
	if err := row.Scan(&kind, &seq); err != nil {
		j.t.Fatal(err)
	}
	return
}

func TestJ17ReconcileLedger(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j17", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	j.mustClaim(j.s, pa, r, we, "a1", 60)
	j.expire(r.ID)
	if n, err := j.s.RecoverExpired(j.ctx, pa); err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	kind, seq := j.lastLedgerSeq("a1")
	if kind != "unknown" {
		t.Fatalf("kind %s", kind)
	}
	rows := func() int { return j.count("SELECT count(*) FROM extraction_ledger") }
	base := rows()
	req := model.ReconcileRequest{OperationID: "op-1", LedgerID: "L-j17", AttemptID: "a1", ExpectedKind: kind, ExpectedSeq: seq, Decision: model.ReconcileStillUnknown, Reason: "checking provider", Evidence: "none yet"}
	// non-operator, stale seq, wrong kind: refused, no effect
	if _, err := j.s.ReconcileLedger(j.ctx, pa, req); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("non-operator: %v", err)
	}
	stale := req
	stale.ExpectedSeq = seq + 99
	if _, err := j.s.ReconcileLedger(j.ctx, owner, stale); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale seq: %v", err)
	}
	wrong := req
	wrong.ExpectedKind = "settle"
	if _, err := j.s.ReconcileLedger(j.ctx, owner, wrong); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("wrong kind: %v", err)
	}
	if rows() != base {
		t.Fatal("refused reconcile wrote a row")
	}
	// still_unknown appends one row, frees nothing
	res, err := j.s.ReconcileLedger(j.ctx, owner, req)
	if err != nil || res.Replayed || res.Seq <= seq {
		t.Fatalf("still_unknown %+v %v", res, err)
	}
	if lt := totals(t, j, j.s, pa, "L-j17"); lt.UnknownReservedPico != 60 || lt.UnknownAttempts != 1 {
		t.Fatalf("still_unknown released: %+v", lt)
	}
	// replay and conflicting payload under the same OperationID
	rep, err := j.s.ReconcileLedger(j.ctx, owner, req)
	if err != nil || !rep.Replayed || rep.Seq != res.Seq || rows() != base+1 {
		t.Fatalf("replay %+v %v rows=%d", rep, err, rows())
	}
	diff := req
	diff.Reason = "something else"
	if _, err := j.s.ReconcileLedger(j.ctx, owner, diff); !errors.Is(err, model.ErrConflict) || model.ReasonOf(err) != model.ReasonRequestConflict {
		t.Fatalf("changed payload: %v", err)
	}
	// known_cost decides once: reserve released, spend counted exactly once
	cost := int64(25)
	known := model.ReconcileRequest{OperationID: "op-2", LedgerID: "L-j17", AttemptID: "a1", ExpectedKind: "reconcile", ExpectedSeq: res.Seq, Decision: model.ReconcileKnownCost, MeteredPicoUSD: &cost, Reason: "invoice seen", Evidence: "inv-1"}
	kres, err := j.s.ReconcileLedger(j.ctx, owner, known)
	if err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-j17"); lt.MeteredPicoUSD != 25 || lt.UnknownReservedPico != 0 || lt.UnknownAttempts != 0 || lt.OpenReservedPico != 0 {
		t.Fatalf("known_cost totals %+v", lt)
	}
	if again, err := j.s.ReconcileLedger(j.ctx, owner, known); err != nil || !again.Replayed || again.Seq != kres.Seq {
		t.Fatalf("known replay %+v %v", again, err)
	}
	// the late executor result neither undoes the decision nor counts again
	late := []byte(`{"late":1}`)
	out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("a1", late, 99), late, 1)
	if err != nil || out.Accepted {
		t.Fatalf("late after decision %+v %v", out, err)
	}
	if lt := totals(t, j, j.s, pa, "L-j17"); lt.MeteredPicoUSD != 25 {
		t.Fatalf("late usage counted twice: %+v", lt)
	}
	// append-only: history kept
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE attempt_id='a1' AND kind IN ('reserve','unknown')"); n != 2 {
		t.Fatalf("original reserve/unknown rows lost (%d)", n)
	}
	// no_call on another attempt frees the reserve and the call
	r2 := j.job(j.s, pa, "L-j17b", subBudget(3, 3))
	w2 := j.work(j.s, pa, r2, 1)
	j.mustClaim(j.s, pa, r2, w2, "b1", 0)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "b1", Status: "unknown"}, 1); err != nil {
		t.Fatal(err)
	}
	k2, s2 := j.lastLedgerSeq("b1")
	if _, err := j.s.ReconcileLedger(j.ctx, owner, model.ReconcileRequest{OperationID: "op-3", LedgerID: "L-j17b", AttemptID: "b1", ExpectedKind: k2, ExpectedSeq: s2, Decision: model.ReconcileNoCall, Reason: "provider confirms no call"}); err != nil {
		t.Fatal(err)
	}
	if lt := totals(t, j, j.s, pa, "L-j17b"); lt.SubscriptionCalls != 0 || lt.UnknownAttempts != 0 {
		t.Fatalf("no_call totals %+v", lt)
	}
	// a resolved attempt cannot be reconciled again
	if _, err := j.s.ReconcileLedger(j.ctx, owner, model.ReconcileRequest{OperationID: "op-4", LedgerID: "L-j17b", AttemptID: "b1", ExpectedKind: "reconcile", ExpectedSeq: 1, Decision: model.ReconcileNoCall, Reason: "again"}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("re-reconcile: %v", err)
	}
}

// ---------------------------------------------------------------- J18

func (j *jfx) manifest(windows ...string) model.SourceManifest {
	m := model.SourceManifest{Version: model.ManifestVersion, SpaceID: "a", ConversationID: "conv-a", ContextID: "ctx", Provider: "fix", Origin: "o",
		ActiveLeafEventID: "a/e2", ProjectionVersion: "p1"}
	for i, w := range windows {
		m.Windows = append(m.Windows, model.WindowRef{Key: model.WindowKey(w), Ordinal: i + 1, WireSHA256: hexSHA("wire" + w), WireBytes: 10})
	}
	m.SourceDigest = m.ComputeSourceDigest()
	return m
}

func TestJ18ObservedProgressAndHoles(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-j18", metBudget(10_000, 4))
	s1, s2 := wspec(r, 1), wspec(r, 2)
	m := j.manifest(string(s1.WindowKey), string(s2.WindowKey))
	p, err := j.s.RecordObserved(j.ctx, pa, m, 5)
	if err != nil || p.ObservedSeq != 5 || p.ObservedManifest != m.SourceDigest || p.SourceStatus != model.ReadOK {
		t.Fatalf("observe %+v %v", p, err)
	}
	if _, err := j.s.RecordObserved(j.ctx, pa, m, 5); err != nil {
		t.Fatalf("exact repeat: %v", err)
	}
	other := j.manifest(string(s1.WindowKey))
	other.ActiveLeafEventID = "a/e1"
	other.SourceDigest = other.ComputeSourceDigest()
	if _, err := j.s.RecordObserved(j.ctx, pa, other, 5); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("same seq, other digest: %v", err)
	}
	if _, err := j.s.RecordObserved(j.ctx, pa, other, 4); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("stale seq: %v", err)
	}
	if p, err := j.s.Progress(j.ctx, pa, "a", "conv-a"); err != nil || p.ObservedManifest != m.SourceDigest || p.ObservedSeq != 5 {
		t.Fatalf("silently rolled back: %+v %v", p, err)
	}
	if _, err := j.s.Progress(j.ctx, pb, "a", "conv-a"); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign progress: %v", err)
	}
	// early window unknown, later window selected
	w1, w2 := j.work(j.s, pa, r, 1), j.work(j.s, pa, r, 2)
	j.mustClaim(j.s, pa, r, w1, "e1", 10)
	if err := j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: "e1", Status: "unknown"}, 1); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"ok":1}`)
	j.mustClaim(j.s, pa, r, w2, "e2", 10)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("e2", payload, 1), payload, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.SelectOutput(j.ctx, pa, w2, "e2", shaOf(payload), 1); err != nil {
		t.Fatal(err)
	}
	p, err = j.s.Progress(j.ctx, pa, "a", "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	states := map[model.WindowKey]model.WorkState{}
	for _, w := range p.Windows {
		states[w.WindowKey] = w.State
	}
	if states[s1.WindowKey] != model.WorkUnknown || states[s2.WindowKey] != model.WorkSelected {
		t.Fatalf("states %v", states)
	}
	if p.AppliedManifest != "" || p.Holes() != 2 || p.CanAdvanceApplied() {
		t.Fatalf("applied advanced from selected/late success: %+v", p)
	}
	// denied / unavailable are neither empty nor gone
	for _, st := range []model.ReadStatus{model.ReadDenied, model.ReadUnavailable} {
		if st == model.ReadDenied { // a denied status is re-verified against the source (P2.2a): make it true
			j.s.gate = policy.GateFunc(func(_ context.Context, r policy.Request) error {
				if r.Operation == policy.SourceRead && r.ObjectID == "conv-a" {
					return errors.New("denied")
				}
				return nil
			})
		}
		err := j.s.MarkSourceStatus(j.ctx, pa, "a", "conv-a", st, "", 100)
		j.s.gate = nil
		if err != nil {
			t.Fatal(err)
		}
		p, err := j.s.Progress(j.ctx, pa, "a", "conv-a")
		if err != nil || p.SourceStatus != st || len(p.Windows) != 2 || p.AppliedManifest != "" || p.CanAdvanceApplied() || p.ObservedManifest != m.SourceDigest {
			t.Fatalf("%s: %+v %v", st, p, err)
		}
	}
	if err := j.s.MarkSourceStatus(j.ctx, pa, "a", "conv-a", "mystery", "", 100); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("bad status: %v", err)
	}
	// a fresh (newer than every status write above) successful observation restores ok
	m2 := j.manifest(string(s1.WindowKey), string(s2.WindowKey))
	m2.ActiveLeafEventID = "a/e1"
	m2.SourceDigest = m2.ComputeSourceDigest()
	if p, err := j.s.RecordObserved(j.ctx, pa, m2, 101); err != nil || p.SourceStatus != model.ReadOK || p.ObservedSeq != 101 {
		t.Fatalf("re-observe %+v %v", p, err)
	}
}

// ---------------------------------------------------------------- contract (decisions §3)

// p23aApplyStoreMethods are the storage.ApplyStore methods P2.3a adds on purpose.
var p23aApplyStoreMethods = map[string]bool{"RecordApplyIntent": true, "ClaimApply": true, "ApplyGuarded": true,
	"RecordApplyOutcome": true, "LoadApply": true, "LoadWindowInstall": true, "VerifyApplyJob": true}

func TestNoApplyStateWriterInJobsCore(t *testing.T) {
	typ := reflect.TypeOf(&Store{})
	for i := 0; i < typ.NumMethod(); i++ {
		n := typ.Method(i).Name
		for _, bad := range []string{"Apply", "Install", "Lineage", "Uninstall", "Marker", "Commit"} {
			if strings.Contains(n, bad) && n != "CommitBatch" && !p23aApplyStoreMethods[n] {
				t.Errorf("exported Store method %s looks like an apply/installation writer (P2.3)", n)
			}
		}
	}
	j := newJFX(t)
	for _, tbl := range []string{"extraction_apply_members"} { // the P2.3a tables (migration 009) are registered now
		if n := j.count("SELECT count(*) FROM sqlite_master WHERE name=?", tbl); n != 0 {
			t.Errorf("P2.3 table %s registered by P2.1", tbl)
		}
	}
	for _, tbl := range []string{"extraction_jobs", "extraction_work", "extraction_epochs", "extraction_attempts", "extraction_ledger", "extraction_ledgers", "extraction_artifacts", "extraction_artifact_roots", "extraction_tasks", "extraction_progress"} {
		if n := j.count("SELECT count(*) FROM sqlite_master WHERE name=?", tbl); n != 1 {
			t.Errorf("P2.1 table %s missing", tbl)
		}
	}
}

// A nil optional cap is stored as NULL and means "not limited"; a pinned nil differs from a set
// value in either direction (ledger_policy_mismatch), and the unlimited dimension never refuses.
func TestJ05NilOptionalCapIsUnlimitedAndPinnedAsNull(t *testing.T) {
	j := newJFX(t)
	rec := j.job(j.s, pa, "L-nil", subBudget(1000, 50)) // MaxUnknownAttempts nil
	if n := j.count("SELECT count(*) FROM extraction_ledgers WHERE ledger_id='L-nil' AND max_unknown_attempts IS NULL AND max_metered_pico IS NULL AND max_calls=1000"); n != 1 {
		t.Fatalf("nil caps not stored as NULL: %d", n)
	}
	// nil vs value, both directions.
	withUnk := subBudget(1000, 50)
	withUnk.MaxUnknownAttempts = model.Cap(7)
	_, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "L-nil", withUnk))
	wantReason(t, err, model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	j.job(j.s, pa, "L-unk", withUnk)
	_, err = j.s.CreateJob(j.ctx, pa, jspec(pa, "L-unk", subBudget(1000, 50)))
	wantReason(t, err, model.ErrConflict, model.ReasonLedgerPolicyMismatch)
	// The identical nil policy joins.
	j.job(j.s, pa, "L-nil", subBudget(1000, 50))
	_ = rec
}
