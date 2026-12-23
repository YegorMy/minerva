package sqlite

import (
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func TestQueuedAttemptSurvivesRecoveryAndSettlesOnce(t *testing.T) {
	j := newJFX(t)
	job, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "batch", metBudget(100, 2)))
	if err != nil {
		t.Fatal(err)
	}
	fence, err := j.s.AcquireProcessingLease(j.ctx, pa, job.ID, "prepare", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	we := j.work(j.s, pa, job, 1)
	req := j.admitReq(job, we, "queued", 40)
	claim, err := j.s.AdmitAndClaimFenced(j.ctx, pa, fence, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.s.QueueAttempt(j.ctx, pa, fence, claim.Attempt.ID, claim.Token+1); err == nil {
		t.Fatal("wrong dispatch token queued")
	}
	if err = j.s.QueueAttempt(j.ctx, pa, fence, claim.Attempt.ID, claim.Token); err != nil {
		t.Fatal(err)
	}
	if err = j.s.QueueAttempt(j.ctx, pa, fence, claim.Attempt.ID, claim.Token); err != nil {
		t.Fatal("queue replay", err)
	}
	other := j.work(j.s, pa, job, 2)
	if _, err = j.s.AdmitAndClaimFenced(j.ctx, pa, fence, j.admitReq(job, other, "ordinary", 40)); err != nil {
		t.Fatal(err)
	}
	// Lifecycle fault injection uses the real current clock, not a history timestamp.
	j.exec("UPDATE extraction_jobs SET lease_expires_at=? WHERE id=?", ts(time.Now()), job.ID)
	h := j.handle()
	if n, err := h.RecoverExpired(j.ctx, pa); err != nil || n != 1 {
		t.Fatalf("only ordinary intent must recover: %d %v", n, err)
	}
	fresh, err := h.AcquireProcessingLease(j.ctx, pa, job.ID, "collect", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := h.AdmitAndClaimFenced(j.ctx, pa, fresh, req)
	if err != nil || replay.Attempt.Status != "queued" || replay.Token != claim.Token {
		t.Fatalf("queued claim changed: %+v %v", replay, err)
	}
	next := req
	next.AttemptID = "second-dispatch"
	if _, err = h.AdmitAndClaimFenced(j.ctx, pa, fresh, next); model.ReasonOf(err) != model.ReasonClaimHeld {
		t.Fatalf("second paid dispatch allowed: %v", err)
	}
	payload := []byte(`{"synthetic":"batch reply"}`)
	res := okResult(claim.Attempt.ID, payload, 7)
	out, err := h.AcceptAttemptResult(j.ctx, pa, res, payload, claim.Token)
	if err != nil || !out.Accepted {
		t.Fatalf("collect: %+v %v", out, err)
	}
	out, err = h.AcceptAttemptResult(j.ctx, pa, res, payload, claim.Token)
	if err != nil || !out.Accepted || !out.Replayed {
		t.Fatalf("collect replay: %+v %v", out, err)
	}
	totals, err := h.LedgerTotals(j.ctx, pa, "batch")
	if err != nil || totals.MeteredPicoUSD != 7 || totals.OpenReservedPico != 0 || totals.UnknownReservedPico != 40 || totals.UnknownAttempts != 1 {
		t.Fatalf("double charge or released reserve: %+v %v", totals, err)
	}
}

func TestQueuedUnexecutedAttemptSettlesZero(t *testing.T) {
	j := newJFX(t)
	job, err := j.s.CreateJob(j.ctx, pa, jspec(pa, "batch", metBudget(100, 1)))
	if err != nil {
		t.Fatal(err)
	}
	fence, err := j.s.AcquireProcessingLease(j.ctx, pa, job.ID, "prepare", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	we := j.work(j.s, pa, job, 1)
	claim, err := j.s.AdmitAndClaimFenced(j.ctx, pa, fence, j.admitReq(job, we, "unexecuted", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err = j.s.QueueAttempt(j.ctx, pa, fence, claim.Attempt.ID, claim.Token); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	res := model.AttemptResult{AttemptID: claim.Attempt.ID, Status: "failed", ErrorCode: "batch_expired", Cost: &zero}
	if err = j.s.FinishAttempt(j.ctx, pa, res, claim.Token); err != nil {
		t.Fatal(err)
	}
	if err = j.s.FinishAttempt(j.ctx, pa, res, claim.Token); err != nil {
		t.Fatal(err)
	}
	totals, err := j.s.LedgerTotals(j.ctx, pa, "batch")
	if err != nil || totals.MeteredPicoUSD != 0 || totals.OpenReservedPico != 0 || totals.UnknownReservedPico != 0 {
		t.Fatalf("unexecuted reserve held: %+v %v", totals, err)
	}
}
