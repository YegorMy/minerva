package sqlite

import (
	"github.com/YegorMy/minerva/model"
	"testing"
)

func TestSolApplyOldEpochFirstCommit(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	ms := one(w.item("m1"))
	w.mapAs("mapped", ms)
	rec := a.mustRecord(w, w.plan(ms))
	fe := a.claim(a.s, rec.ApplyID, "worker")
	a.exec("UPDATE extraction_jobs SET lease_expires_at='2000-01-01T00:00:00.000000000Z'")
	newWE, err := a.s.NewEpoch(a.ctx, pa, w.we.WorkKey, model.ReasonGuardSourceChanged, "")
	if err != nil {
		t.Fatal(err)
	}
	if newWE.Epoch == w.we.Epoch {
		t.Fatal("epoch did not advance")
	}
	before := a.snap()
	r, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err == nil {
		t.Fatalf("superseded epoch first commit accepted: outcome=%s old=%d current=%d beliefs=%d", r.Outcome, w.we.Epoch, newWE.Epoch, a.beliefs())
	}
	a.wantSame(before, "stale epoch must not write")
}

func TestSolApplyCompleteUsesWholeLayout(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	m1, m2 := w.item("m1"), w.item("m2")
	w.mapAs("mapped", []model.PlanMember{m1, m2})
	rec := a.mustRecord(w, w.plan(one(m1)))
	fe := a.claim(a.s, rec.ApplyID, "worker")
	a.exec("DELETE FROM extraction_window_units WHERE work_key=? AND epoch=? AND unit_ix=1", w.we.WorkKey, w.we.Epoch)
	before := a.snap()
	r, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, fe)
	if err == nil {
		inst, _ := a.s.LoadWindowInstall(a.ctx, pa, w.we)
		t.Fatalf("missing planned unit became complete: outcome=%s complete=%v units=%d beliefs=%d", r.Outcome, inst.Complete, len(inst.Units), a.beliefs())
	}
	a.wantSame(before, "corrupt layout must not write")
}

func TestSolApplyEmptyReplayChecksInstallation(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	w.mapAs("empty", nil)
	rec, _ := a.commit(w, nil)
	a.exec("UPDATE extraction_window_install SET install='',outcome='',complete=0 WHERE work_key=? AND epoch=?", w.we.WorkKey, w.we.Epoch)
	r, err := a.s.ApplyGuarded(a.ctx, pa, rec.ApplyID, model.ApplyFence{})
	if err == nil {
		t.Fatalf("empty replay accepted damaged installation: outcome=%s replayed=%v", r.Outcome, r.Replayed)
	}
}

func TestSolApplyIntentJobMembership(t *testing.T) {
	a := newAFX(t)
	w := a.win(0)
	ms := one(w.item("m1"))
	w.mapAs("mapped", ms)
	spec := a.j.rec.JobSpec
	spec.Scope = []string{"another-conversation"}
	j, err := a.s.CreateJob(a.ctx, pa, spec)
	if err != nil {
		t.Fatal(err)
	}
	in := w.intent(w.plan(ms))
	in.JobID = j.ID
	if _, err := a.s.RecordApplyIntent(a.ctx, pa, in); err == nil {
		t.Fatal("intent accepted under job without this work/conversation")
	}
}
