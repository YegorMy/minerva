package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestReadJobQueueCountsGlobalAttemptsWithoutRecoveryOrSourceReads(t *testing.T) {
	j := newJFX(t)
	a, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "A", metBudget(1000, 2)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "B", metBudget(1000, 2)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := j.s.AcquireProcessingLease(j.ctx, pa, a.ID, "queue-test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 5; n++ {
		we := j.work(j.s, pa, a, n)
		if shared := j.work(j.s, pa, b, n); shared != we {
			t.Fatal("jobs did not share work")
		}
		if n == 5 {
			continue
		} // untouched work
		id := fmt.Sprintf("a%d", n)
		claim, err := j.s.AdmitAndClaimFenced(j.ctx, pa, f, j.admitReq(a, we, id, 40))
		if err != nil {
			t.Fatal(err)
		}
		switch n {
		case 1:
			err = j.s.QueueAttempt(j.ctx, pa, f, id, claim.Token)
		case 2:
			err = j.s.FinishAttempt(j.ctx, pa, model.AttemptResult{AttemptID: id, Status: "unknown"}, claim.Token)
		case 3:
			payload := []byte(`{"synthetic":"known"}`)
			_, err = j.s.AcceptAttemptResult(j.ctx, pa, okResult(id, payload, 7), payload, claim.Token)
			if err == nil {
				_, err = j.s.SelectOutput(j.ctx, pa, we, id, shaOf(payload), claim.Token)
			}
		case 4: // an ordinary intent whose lease expires below
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	j.exec("UPDATE extraction_jobs SET lease_expires_at=? WHERE id=?", ts(time.Now().Add(-time.Second)), a.ID)
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead {
			return errors.New("queue must not read source")
		}
		return nil
	})
	ro, err := OpenReadOnly(j.ctx, j.root, nil, gate)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rows := j.count("SELECT count(*) FROM extraction_ledger")
	qa, err := ro.ReadJobQueue(j.ctx, pa, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	qb, err := ro.ReadJobQueue(j.ctx, pa, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if qa.WorkWindows != 5 || qa.EligibleWindows != 1 || qb.WorkWindows != 5 || qb.EligibleWindows != 1 {
		t.Fatalf("wrong eligibility A=%+v B=%+v", qa, qb)
	}
	if qa.Ledger.MeteredPicoUSD != 7 || qa.Ledger.OpenReservedPico != 80 || qa.Ledger.UnknownReservedPico != 40 || qb.Ledger != (model.LedgerTotals{}) {
		t.Fatalf("ledger changed/mixed A=%+v B=%+v", qa.Ledger, qb.Ledger)
	}
	if j.str("SELECT status FROM extraction_attempts WHERE id='a4'") != "intent" || j.count("SELECT count(*) FROM extraction_ledger") != rows {
		t.Fatal("queue recovered or wrote accounting")
	}
	if _, err = ro.ReadJobQueue(j.ctx, pb, a.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign principal %v", err)
	}
	if _, err = ro.ReadJobQueue(j.ctx, pa, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing job %v", err)
	}
}
