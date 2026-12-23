package sqlite

// RFC-014 P2.2b-b1, types section 6 (R1 + refinements 1 and 2). RED vectors:
//
//	R1/E08/E14 worker paused before admission, takeover, resume   TestP22b_R1_PausedBeforeAdmissionCannotAdmit
//	R1/E11/E14 worker paused before reclaim, takeover, resume     TestP22b_R1_PausedBeforeReclaimCannotReclaim
//	Ref.1/E09 RejectAccepted identity, claim owner, claim bump    TestP22b_Ref1_RejectAcceptedChecksClaimIdentity
//	Ref.1/E09 replay compares the full identity                   TestP22b_Ref1_RejectAcceptedReplayComparesFullIdentity
//	Ref.2/E10 RecordMapping metadata vs body, no mutation          TestP22b_Ref2_RecordMappingMetadataMustBeConsistent
//
// "Paused" is modelled deterministically: worker A obtains its fence and then does nothing while the
// lease expires and B takes the same job; A's next call carries the stale term.

import (
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
)

func (j *pjob) captureOnly(i int) (model.WorkEpoch, model.CaptureRef) {
	j.f.t.Helper()
	we := j.f.newWork(pa, j.rec, "sc", j.cr.Windows[i])
	ref, err := j.f.s.CaptureWindow(j.f.ctx, pa, j.rec.ID, j.f.capReq(pa, j.rec, we, j.cr, i, "sc"))
	if err != nil {
		j.f.t.Fatal(err)
	}
	return we, ref
}

func (j *pjob) admitReq(we model.WorkEpoch, ref model.CaptureRef, attempt string) model.AdmitRequest {
	return model.AdmitRequest{WorkEpoch: we, AttemptID: attempt, Fingerprint: "fp-1", Guard: ref.Guard}
}

func (f *pfx) noClaimState(we model.WorkEpoch) {
	f.t.Helper()
	if n := f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch); n != 0 {
		f.t.Fatalf("claim_seq %d after a refused fenced call", n)
	}
	if n := f.count("SELECT count(*) FROM extraction_attempts WHERE work_key=?", we.WorkKey); n != 0 {
		f.t.Fatalf("%d attempts", n)
	}
}

func TestP22b_R1_PausedBeforeAdmissionCannotAdmit(t *testing.T) {
	for _, sameOwner := range []bool{true, false} {
		name := map[bool]string{true: "same_owner_string", false: "other_owner"}[sameOwner]
		t.Run(name, func(t *testing.T) {
			f := newPFX(t)
			j := f.newPJob("A") // term 1
			we, ref := j.captureOnly(0)
			stale := j.fence
			ownerB := "B"
			if sameOwner {
				ownerB = "A"
			}
			f.expire(j.rec.ID)
			h2 := f.handle()
			fb, err := h2.AcquireProcessingLease(f.ctx, pa, j.rec.ID, ownerB, time.Hour)
			if err != nil || fb.LeaseTerm != stale.LeaseTerm+1 {
				t.Fatalf("takeover %+v %v", fb, err)
			}
			_, err = f.s.AdmitAndClaimFenced(f.ctx, pa, stale, j.admitReq(we, ref, "att-stale"))
			wantFence(t, err, "paused worker admission")
			f.noClaimState(we)
			if n := f.count("SELECT count(*) FROM extraction_ledger WHERE ledger_id=?", j.rec.LedgerID); n != 0 {
				t.Fatalf("%d ledger rows (reserve) from a stale admission", n)
			}
			c, err := h2.AdmitAndClaimFenced(f.ctx, pa, fb, j.admitReq(we, ref, "att-b"))
			if err != nil || c.Token == 0 {
				t.Fatalf("B admission: %+v %v", c, err)
			}
			if _, err := f.s.AdmitAndClaimFenced(f.ctx, pb, fb, j.admitReq(we, ref, "att-b")); !errors.Is(err, model.ErrDenied) {
				t.Fatalf("foreign principal: %v", err)
			}
		})
	}
}

func TestP22b_R1_PausedBeforeReclaimCannotReclaim(t *testing.T) {
	for _, sameOwner := range []bool{true, false} {
		name := map[bool]string{true: "same_owner_string", false: "other_owner"}[sameOwner]
		t.Run(name, func(t *testing.T) {
			f := newPFX(t)
			j := f.newPJob("A") // term 1
			we, ref := j.captureOnly(0)
			c, err := f.s.AdmitAndClaimFenced(f.ctx, pa, j.fence, j.admitReq(we, ref, "att-a"))
			if err != nil {
				t.Fatalf("A admission: %v", err)
			}
			payload := []byte(`{"items":[],"w":0}`)
			if out, err := f.s.AcceptAttemptResult(f.ctx, pa, okResult("att-a", payload, 0), payload, c.Token); err != nil || !out.Accepted {
				t.Fatalf("accept: %+v %v", out, err)
			}
			stale := j.fence // A pauses here
			ownerB := "B"
			if sameOwner {
				ownerB = "A"
			}
			f.expire(j.rec.ID)
			fb, err := f.s.AcquireProcessingLease(f.ctx, pa, j.rec.ID, ownerB, time.Hour)
			if err != nil || fb.LeaseTerm != stale.LeaseTerm+1 {
				t.Fatalf("takeover %+v %v", fb, err)
			}
			seqBefore := f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=?", we.WorkKey)
			attempts := f.count("SELECT count(*) FROM extraction_attempts")
			rows := f.count("SELECT count(*) FROM extraction_ledger")
			tok, err := f.s.ReclaimAcceptedFenced(f.ctx, pa, stale, we)
			wantFence(t, err, "paused worker reclaim")
			if tok != 0 {
				t.Fatalf("a stale reclaim returned token %d", tok)
			}
			if f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=?", we.WorkKey) != seqBefore {
				t.Fatal("stale reclaim moved the claim")
			}
			if sel, err := f.s.SelectOutput(f.ctx, pa, we, "att-a", shaOf(payload), c.Token); err == nil && sel {
				t.Fatal("the paused worker selected with its old token")
			}
			// B recovers the accepted result: no new attempt, no new spend
			tokB, err := f.s.ReclaimAcceptedFenced(f.ctx, pa, fb, we)
			if err != nil || tokB == 0 {
				t.Fatalf("B reclaim: %v %v", tokB, err)
			}
			if sel, err := f.s.SelectOutput(f.ctx, pa, we, "att-a", shaOf(payload), tokB); err != nil || !sel {
				t.Fatalf("B select: %v %v", sel, err)
			}
			if f.count("SELECT count(*) FROM extraction_attempts") != attempts || f.count("SELECT count(*) FROM extraction_ledger") != rows {
				t.Fatal("recovery created an attempt or a ledger row")
			}
		})
	}
}

// second job on the same config that is merely subscribed to the work
func (f *pfx) subscribedJob(j *pjob, we model.WorkEpoch) (model.JobRecord, model.ProcessingFence) {
	f.t.Helper()
	spec := model.JobSpec{SpaceID: "a", Principal: pa.Principal, Config: j.cfg, ConfigID: j.cfg.ID(), Scope: []string{"sc"}, LedgerID: j.rec.LedgerID + "-2", Budget: subBudget(100, 3)}
	rec, err := f.s.CreateJob(f.ctx, pa, spec)
	if err != nil {
		f.t.Fatal(err)
	}
	d, err := f.s.LoadWork(f.ctx, pa, we.WorkKey)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, _, err := f.s.EnsureWork(f.ctx, pa, rec.ID, d.Work.WorkSpec); err != nil {
		f.t.Fatal(err)
	}
	fence, err := f.s.AcquireProcessingLease(f.ctx, pa, rec.ID, "other", time.Hour)
	if err != nil {
		f.t.Fatal(err)
	}
	return rec, fence
}

func TestP22b_Ref1_RejectAcceptedChecksClaimIdentity(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.accepted(0)
	_, fence2 := f.subscribedJob(j, w.we)
	acceptedStill := func(what string) {
		t.Helper()
		if f.count("SELECT accepted FROM extraction_attempts WHERE id=?", w.attempt) != 1 {
			t.Fatalf("%s rejected the attempt", what)
		}
		if f.count("SELECT count(*) FROM extraction_epochs WHERE work_key=? AND claim_job_id=?", w.we.WorkKey, j.rec.ID) != 1 {
			t.Fatalf("%s cleared the claim", what)
		}
	}
	seq := f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=?", w.we.WorkKey)
	// a job merely subscribed to the same WorkKey cannot reject another job's accepted output
	if err := f.s.RejectAccepted(f.ctx, pa, w.invalid(model.ReasonItemDuplicateID), fence2); err == nil {
		t.Fatal("a subscribed job rejected another job's output")
	}
	acceptedStill("subscribed job")
	bad := w.invalid(model.ReasonItemDuplicateID)
	bad.AttemptID = "att-other"
	if err := f.s.RejectAccepted(f.ctx, pa, bad, j.fence); err == nil {
		t.Fatal("wrong attempt id accepted")
	}
	bad = w.invalid(model.ReasonItemDuplicateID)
	bad.OutputSHA256 = shaOf([]byte("another output"))
	if err := f.s.RejectAccepted(f.ctx, pa, bad, j.fence); err == nil {
		t.Fatal("inexact OutputSHA256 accepted")
	}
	bad = w.invalid(model.ReasonItemDuplicateID)
	bad.OutputSHA256 = ""
	if err := f.s.RejectAccepted(f.ctx, pa, bad, j.fence); err == nil {
		t.Fatal("a rejection after durable accept needs the output sha")
	}
	acceptedStill("wrong identity")
	if n := f.tryCount("SELECT count(*) FROM extraction_window_outcomes"); n != 0 {
		t.Fatalf("%d outcome rows from refused rejections", n)
	}
	if f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=?", w.we.WorkKey) != seq {
		t.Fatal("claim_seq moved by a refused rejection")
	}
	// the right one: outcome and claim release are atomic
	if err := f.s.RejectAccepted(f.ctx, pa, w.invalid(model.ReasonItemDuplicateID), j.fence); err != nil {
		t.Fatal(err)
	}
	if got := f.count("SELECT claim_seq FROM extraction_epochs WHERE work_key=?", w.we.WorkKey); got <= seq {
		t.Fatalf("claim_seq %d not bumped from %d", got, seq)
	}
	if f.count("SELECT count(*) FROM extraction_epochs WHERE work_key=? AND claim_job_id IS NULL AND claim_attempt_id IS NULL", w.we.WorkKey) != 1 {
		t.Fatal("claim not cleared")
	}
	if _, err := f.s.SelectOutput(f.ctx, pa, w.we, w.attempt, w.sha, w.claim.Token); err == nil {
		t.Fatal("the old claim token still selects")
	}
}

func TestP22b_Ref1_RejectAcceptedReplayComparesFullIdentity(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.accepted(0)
	rec := w.invalid(model.ReasonItemDuplicateID)
	if err := f.s.RejectAccepted(f.ctx, pa, rec, j.fence); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RejectAccepted(f.ctx, pa, rec, j.fence); err != nil {
		t.Fatalf("exact replay: %v", err)
	}
	other := rec
	other.Cause = model.ReasonQuoteNotFound
	if err := f.s.RejectAccepted(f.ctx, pa, other, j.fence); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("different cause: %v", err)
	}
	other = rec
	other.Reason = model.ReasonWindowFailed
	if err := f.s.RejectAccepted(f.ctx, pa, other, j.fence); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("different reason: %v", err)
	}
	other = rec
	other.OutputSHA256 = shaOf([]byte("x"))
	if err := f.s.RejectAccepted(f.ctx, pa, other, j.fence); err == nil {
		t.Fatal("different output sha replayed")
	}
	if o := f.outcome(w.we); o.Cause != model.ReasonItemDuplicateID || o.OutputSHA256 != w.sha {
		t.Fatalf("stored identity changed: %+v", o)
	}
}

func TestP22b_Ref2_RecordMappingMetadataMustBeConsistent(t *testing.T) {
	f := newPFX(t)
	j := f.newPJob("A")
	w := j.selected(0)
	body := w.body("mapped", 3, 2, 1)
	good := w.mapping("mapped", 3, 2, 1, body)
	mut := map[string]func(*model.MappingRecord){
		"total != accepted+rejected": func(r *model.MappingRecord) { r.ItemsTotal = 9 },
		"negative count":             func(r *model.MappingRecord) { r.ItemsRejected, r.ItemsAccepted = -1, 4 },
		"empty with items":           func(r *model.MappingRecord) { r.Outcome = "empty" },
		"all_rejected with accepted": func(r *model.MappingRecord) { r.Outcome = "all_rejected" },
		"mapped with none accepted":  func(r *model.MappingRecord) { r.ItemsAccepted, r.ItemsRejected = 0, 3 },
		"unsorted counts": func(r *model.MappingRecord) {
			r.Counts = []model.ReasonCount{{Reason: model.ReasonQuoteNotFound, N: 1}, {Reason: model.ReasonEvidenceUnresolved, N: 1}}
		},
		"body hash":  func(r *model.MappingRecord) { r.BodySHA256 = shaOf([]byte("other body")) },
		"empty body": func(r *model.MappingRecord) {},
	}
	for name, m := range mut {
		r := good
		m(&r)
		b := body
		if name == "empty body" {
			b = nil
		}
		if err := f.s.RecordMapping(f.ctx, pa, r, b, j.fence); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: want invalid, got %v", name, err)
		}
	}
	if _, _, err := f.s.LoadMapping(f.ctx, pa, w.we, w.sha, j.cfg.MapperID()); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("refused metadata left a mapping: %v", err)
	}
	if n := f.tryCount("SELECT count(*) FROM extraction_mappings") + f.tryCount("SELECT count(*) FROM extraction_artifacts WHERE kind='mapping'"); n != 0 {
		t.Fatalf("%d rows or bodies after refusals", n)
	}
	if st, _ := f.workState(w.we); st != model.WorkSelected {
		t.Fatalf("work state moved: %s", st)
	}
	// MapperID is compared with the one computed from the STORED work config, not the caller's claim
	other := j.cfg
	other.TimePolicy = "time-policy/9"
	r := good
	r.MapperID = other.MapperID()
	wantReason(t, f.s.RecordMapping(f.ctx, pa, r, body, j.fence), model.ErrConflict, model.ReasonConfigMismatch)
	if err := f.s.RecordMapping(f.ctx, pa, good, body, j.fence); err != nil {
		t.Fatalf("valid record: %v", err)
	}
}
