package morpheus

import (
	"encoding/json"
	"github.com/YegorMy/minerva/model"
	"testing"
)

func TestSolP23DeltaReplayDetectsMissingCommittedUnit(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good", "good")
	first := e.applyOK(e.applier("A", e.st), we)
	if len(first.ApplyIDs) != 2 {
		t.Fatal("fixture", first)
	}
	if _, err := e.raw.ExecContext(e.ctx, "DELETE FROM extraction_window_units WHERE work_key=? AND epoch=? AND unit_ix=1", we.WorkKey, we.Epoch); err != nil {
		t.Fatal(err)
	}
	before := e.applyCounts()
	h := &hookApply{ApplyStore: e.st}
	r, err := e.applier("B", h).ApplyWindow(e.ctx, e.job.ID, we)
	if err == nil && r.Disposition == ApplyDone {
		t.Fatalf("missing committed unit accepted complete: guarded=%d ids=%v units=%d complete=%v", h.guarded, r.ApplyIDs, len(r.Install.Units), r.Install.Complete)
	}
	if e.applyCounts() != before || e.gen.count() != gens {
		t.Fatal("verification wrote/generated")
	}
}

func TestSolP23DeltaHistoricalReplayDoesNotCheckExecutablePolicy(t *testing.T) {
	e := newEnv(t, false)
	e.cfg.ApplyPolicy = "apply-policy/retired"
	e.job = e.newJob("historical-policy", e.job.Budget)
	we, gens := e.mappedWindow(0, "good")
	// Seed a committed historical fixture as if an older binary implemented this policy.
	// Temporarily substitute only the policy support field during setup. Restore the exact
	// pinned ConfigID/config JSON before the actual review call; all stored plan/work/job
	// identities then consistently name the retired policy.
	old, _ := json.Marshal(e.cfg)
	supported := e.cfg
	supported.ApplyPolicy = model.ApplyPolicyVersion
	raw, _ := json.Marshal(supported)
	if _, err := e.raw.ExecContext(e.ctx, "UPDATE extraction_jobs SET config_json=? WHERE id=?", string(raw), e.job.ID); err != nil {
		t.Fatal(err)
	}
	first := e.applyOK(e.applier("A", e.st), we)
	if _, err := e.raw.ExecContext(e.ctx, "UPDATE extraction_jobs SET config_json=? WHERE id=?", string(old), e.job.ID); err != nil {
		t.Fatal(err)
	}
	job, err := e.st.LoadJob(e.ctx, pa, e.job.ID)
	if err != nil || job.Config.ID() != job.ConfigID {
		t.Fatalf("inconsistent fixture config: %+v %v", job, err)
	}
	if _, err := e.st.ApplyGuarded(e.ctx, pa, first.ApplyIDs[0], model.ApplyFence{}); err != nil {
		t.Fatal("direct verification", err)
	}
	before := e.applyCounts()
	h := &hookApply{ApplyStore: e.st}
	r, err := e.applier("B", h).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyDone || h.guarded != 1 {
		t.Fatalf("historical verification blocked by executable policy: disp=%s reason=%s guarded=%d err=%v", r.Disposition, r.Reason, h.guarded, err)
	}
	if e.applyCounts() != before || e.gen.count() != gens {
		t.Fatal("verification wrote/generated")
	}
}
