package morpheus

import (
	"github.com/YegorMy/minerva/model"
	"testing"
)

func TestSolApplyCommittedReplayDoesNotNeedCaptureOrMapping(t *testing.T) {
	for _, table := range []string{"extraction_captures", "extraction_mappings"} {
		t.Run(table, func(t *testing.T) {
			e := newEnv(t, false)
			we, gens := e.mappedWindow(0, "good")
			first := e.applyOK(e.applier("A", e.st), we)
			if _, err := e.raw.ExecContext(e.ctx, "DELETE FROM "+table+" WHERE work_key=? AND epoch=?", we.WorkKey, we.Epoch); err != nil {
				t.Fatal(err)
			}
			before := e.applyCounts()
			// The storage replay remains valid: plan, receipts and source authorization are intact.
			if _, err := e.st.ApplyGuarded(e.ctx, pa, first.ApplyIDs[0], model.ApplyFence{}); err != nil {
				t.Fatal("direct replay failed", err)
			}
			h := &hookApply{ApplyStore: e.st}
			r, err := e.applier("B", h).ApplyWindow(e.ctx, e.job.ID, we)
			if err != nil || r.Disposition != ApplyDone || h.guarded != 1 {
				t.Fatalf("committed replay blocked before verifier: disposition=%s reason=%s guarded=%d err=%v", r.Disposition, r.Reason, h.guarded, err)
			}
			if e.applyCounts() != before || e.gen.count() != gens || h.intents != 0 {
				t.Fatal("replay changed state or generated")
			}
		})
	}
}

func TestSolApplyExistingIntentStillChecksJob(t *testing.T) {
	e := newEnv(t, false)
	we, _ := e.mappedWindow(0, "good")
	h := &hookApply{ApplyStore: e.st, beforeGuarded: func() error { return errCrash }}
	r, err := e.applier("A", h).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyCommitUnknown {
		t.Fatal("setup failed", r, err)
	}
	if _, err := e.raw.ExecContext(e.ctx, "UPDATE extraction_applies SET claim_expires_at=?", pastTS); err != nil {
		t.Fatal(err)
	}
	r, err = e.applier("B", e.st).ApplyWindow(e.ctx, "does-not-exist", we)
	if err == nil && r.Disposition == ApplyDone || e.applyCounts().beliefs != 0 {
		t.Fatalf("nonexistent job executed existing intent: disposition=%s err=%v beliefs=%d", r.Disposition, err, e.applyCounts().beliefs)
	}
}

func TestSolApplyUnsupportedPolicy(t *testing.T) {
	e := newEnv(t, false)
	e.cfg.ApplyPolicy = "apply-policy/unsupported"
	e.job = e.newJob("future-policy", e.job.Budget)
	we, _ := e.mappedWindow(0, "good")
	r, err := e.applier("A", e.st).ApplyWindow(e.ctx, e.job.ID, we)
	if err == nil && r.Disposition == ApplyDone || e.applyCounts().beliefs != 0 {
		t.Fatalf("unsupported pinned apply policy used current implementation: disposition=%s err=%v beliefs=%d", r.Disposition, err, e.applyCounts().beliefs)
	}
}
