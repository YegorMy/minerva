package morpheus

// RFC-014 P2.3a phase B RED vectors: Executor.ApplyWindow end-to-end over the REAL sqlite Store
// and a counting fake Generator. Apply and resume never call the Generator (0 Generate after the
// window was mapped). Spec: RFC-014-p2-3a-4a-types.md section 2, acceptance A01-A10 / C02.
//
// vector                                                                  -> test
//
//	A01-A08 mapped window of two units: intents, claims, applies, Complete,
//	    replay on repeat, 0 Generate                                         TestB3_ApplyWindowEndToEnd
//	A06 valid empty window -> empty_applied, no belief                       TestB3_ApplyEmptyWindow
//	A06 all_rejected stays a hole                                            TestB3_ApplyAllRejectedIsAHole
//	    unmapped window is a hole, nothing recorded                          TestB3_ApplyUnmappedWindowIsAHole
//	    nil Apply store -> unsupported_mode before any call                  TestB3_ApplyNeedsAnApplyStore
//	A07 lost ApplyGuarded reply -> commit_unknown -> one retry = replay       TestB3_ApplyLostReplyRetriesOnceAsReplay
//	A07 lost twice -> commit_unknown; a later run replays                    TestB3_ApplyLostTwiceStaysCommitUnknownThenReplays
//	A05 crash before apply: live claim is busy; after expiry the existing
//	    intent is loaded as is (no RecordApplyIntent) and applied            TestB3_ApplyCrashThenTakeoverUsesTheExistingIntent
//	A03 stale at apply: stale outcome recorded, stops at the first unit,
//	    never retried                                                        TestB3_ApplyStaleStopsAndIsNotRetried
//	R3  committed unit is verified by replay: a missing receipt is a hole;
//	    no intent is rebuilt                                              TestB3_ApplyCommittedUnitIsVerifiedByReplay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/runner"
	"github.com/YegorMy/minerva/storage"
)

// hookApply wraps the real ApplyStore with fault and observation hooks.
type hookApply struct {
	storage.ApplyStore
	intents, claims, guarded int
	beforeGuarded            func() error
	afterGuarded             func(err error) error
}

func (h *hookApply) RecordApplyIntent(ctx context.Context, a model.Auth, in model.ApplyIntent) (model.ApplyRecord, error) {
	h.intents++
	return h.ApplyStore.RecordApplyIntent(ctx, a, in)
}

func (h *hookApply) ClaimApply(ctx context.Context, a model.Auth, id, owner string, ttl time.Duration) (model.ApplyFence, error) {
	h.claims++
	return h.ApplyStore.ClaimApply(ctx, a, id, owner, ttl)
}

func (h *hookApply) ApplyGuarded(ctx context.Context, a model.Auth, id string, f model.ApplyFence) (model.GuardedApplyResult, error) {
	h.guarded++
	if h.beforeGuarded != nil {
		if err := h.beforeGuarded(); err != nil {
			return model.GuardedApplyResult{}, err
		}
	}
	r, err := h.ApplyStore.ApplyGuarded(ctx, a, id, f)
	if h.afterGuarded != nil {
		err = h.afterGuarded(err)
	}
	return r, err
}

// applier builds a pure Executor (no Generator, price or template) with the apply seam.
func (e *env) applier(owner string, as storage.ApplyStore) *Executor {
	e.t.Helper()
	return e.exec(e.st, owner, false, func(c *Config) { c.Apply = as })
}

// mappedWindow runs window i once with the given item kinds; afterwards the fake Generator is never called again.
func (e *env) mappedWindow(i int, kinds ...string) (model.WorkEpoch, int) {
	e.t.Helper()
	if len(e.cr.Windows) <= i {
		e.t.Fatalf("fixture needs window %d, got %d", i, len(e.cr.Windows))
	}
	e.gen.always(runner.StatusOK, kinds...)
	we := e.work(i)
	e.mustRun(e.exec(e.st, "gen", true), we)
	if e.gen.count() != 1 {
		e.t.Fatalf("setup used %d Generate calls", e.gen.count())
	}
	return we, e.gen.count()
}

func (e *env) applyOK(x *Executor, we model.WorkEpoch) ApplyResult {
	e.t.Helper()
	r, err := x.ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyDone {
		e.t.Fatalf("ApplyWindow: %+v %v", r, err)
	}
	return r
}

type applyCounts struct{ beliefs, receipts, applies, owned, committed int }

func (e *env) applyCounts() applyCounts {
	return applyCounts{e.count("SELECT count(*) FROM belief_revisions"), e.count("SELECT count(*) FROM request_receipts"),
		e.count("SELECT count(*) FROM extraction_applies"), e.count("SELECT count(*) FROM extraction_owned"),
		e.count("SELECT count(*) FROM extraction_applies WHERE state='committed'")}
}

func TestB3_ApplyWindowEndToEnd(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good", "good")
	x := e.applier("ap1", e.st)
	r := e.applyOK(x, we)
	if len(r.ApplyIDs) != 2 || !r.Install.Complete || r.Install.Outcome != model.OutcomeApplied || r.Install.Install != model.InstallActive || len(r.Install.Units) != 2 {
		t.Fatalf("result %+v", r)
	}
	c := e.applyCounts()
	if c.beliefs != 2 || c.applies != 2 || c.committed != 2 || c.owned != 2 || c.receipts != 2 {
		t.Fatalf("counts %+v", c)
	}
	if st := e.detail(we).Work.State; st != model.WorkApplied {
		t.Fatalf("work state %s", st)
	}
	// a repeat is a pure replay: same ids, nothing new
	wm := e.count("SELECT value FROM watermarks WHERE name='memory'")
	r2 := e.applyOK(e.applier("ap2", e.st), we)
	if len(r2.ApplyIDs) != 2 || r2.ApplyIDs[0] != r.ApplyIDs[0] || r2.ApplyIDs[1] != r.ApplyIDs[1] || e.applyCounts() != c ||
		e.count("SELECT value FROM watermarks WHERE name='memory'") != wm {
		t.Fatalf("repeat %+v counts %+v", r2, e.applyCounts())
	}
	if e.gen.count() != gens {
		t.Fatalf("apply called the Generator: %d -> %d", gens, e.gen.count())
	}
}

func TestB3_ApplyEmptyWindow(t *testing.T) {
	e := newEnv(t, false)
	we, _ := e.mappedWindow(0) // no items
	r := e.applyOK(e.applier("ap1", e.st), we)
	if len(r.ApplyIDs) != 1 || !r.Install.Complete || r.Install.Outcome != model.OutcomeEmptyApplied {
		t.Fatalf("empty window %+v", r)
	}
	if c := e.applyCounts(); c.beliefs != 0 || c.owned != 0 || c.committed != 1 {
		t.Fatalf("counts %+v", c)
	}
	if st := e.detail(we).Work.State; st != model.WorkEmptyApplied {
		t.Fatalf("work state %s", st)
	}
}

func TestB3_ApplyAllRejectedIsAHole(t *testing.T) {
	e := newEnv(t, false)
	we, _ := e.mappedWindow(0, "bad")
	r, err := e.applier("ap1", e.st).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyHole || r.Reason != model.ReasonAllItemsRejected {
		t.Fatalf("all_rejected: %+v %v", r, err)
	}
	if c := e.applyCounts(); c != (applyCounts{}) {
		t.Fatalf("a hole recorded %+v", c)
	}
}

func TestB3_ApplyUnmappedWindowIsAHole(t *testing.T) {
	e := newEnv(t, false)
	we := e.work(0)
	r, err := e.applier("ap1", e.st).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyHole || r.Reason != model.ReasonUnsupportedMode {
		t.Fatalf("unmapped: %+v %v", r, err)
	}
	if c := e.applyCounts(); c != (applyCounts{}) || e.gen.count() != 0 {
		t.Fatalf("unmapped window wrote %+v / generated %d", c, e.gen.count())
	}
}

func TestB3_ApplyNeedsAnApplyStore(t *testing.T) {
	e := newEnv(t, false)
	we, _ := e.mappedWindow(0, "good")
	_, err := e.applier("ap1", nil).ApplyWindow(e.ctx, e.job.ID, we)
	wantReason(t, err, model.ErrInvalid, model.ReasonUnsupportedMode)
	if e.applyCounts().applies != 0 {
		t.Fatal("nothing may be recorded without an apply store")
	}
}

func TestB3_ApplyLostReplyRetriesOnceAsReplay(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good")
	h := &hookApply{ApplyStore: e.st}
	lost := 1
	h.afterGuarded = func(err error) error {
		if err == nil && lost > 0 {
			lost--
			return errLost // the commit happened, the reply did not arrive
		}
		return err
	}
	r := e.applyOK(e.applier("ap1", h), we)
	if h.guarded != 2 || len(r.ApplyIDs) != 1 || !r.Install.Complete {
		t.Fatalf("guarded calls %d, result %+v", h.guarded, r)
	}
	if c := e.applyCounts(); c.beliefs != 1 || c.committed != 1 {
		t.Fatalf("counts %+v: the retry must be a replay", c)
	}
	if e.gen.count() != gens {
		t.Fatal("Generate on apply")
	}
}

func TestB3_ApplyLostTwiceStaysCommitUnknownThenReplays(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good")
	h := &hookApply{ApplyStore: e.st}
	h.afterGuarded = func(err error) error {
		if err == nil {
			return errLost
		}
		return err
	}
	r, err := e.applier("ap1", h).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyCommitUnknown || len(r.ApplyIDs) != 1 {
		t.Fatalf("lost twice: %+v %v", r, err)
	}
	if h.guarded != 2 {
		t.Fatalf("exactly one retry, got %d guarded calls", h.guarded)
	}
	// the data is committed; a later run (new process) only verifies by replay
	before := e.applyCounts()
	r2 := e.applyOK(e.applier("ap2", e.st), we)
	if !r2.Install.Complete || e.applyCounts() != before || e.gen.count() != gens {
		t.Fatalf("later run %+v counts %+v", r2, e.applyCounts())
	}
}

func TestB3_ApplyCrashThenTakeoverUsesTheExistingIntent(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good")
	crash := &hookApply{ApplyStore: e.st}
	crash.beforeGuarded = func() error { return errCrash } // dies after Record+Claim, before the commit
	r, err := e.applier("ap1", crash).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyCommitUnknown || len(r.ApplyIDs) != 1 {
		t.Fatalf("crash: %+v %v", r, err)
	}
	if e.applyCounts().beliefs != 0 {
		t.Fatal("nothing was committed")
	}
	// a second worker meets the live claim of the dead one
	b := &hookApply{ApplyStore: e.st}
	r2, err := e.applier("ap2", b).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r2.Disposition != ApplyBusy {
		t.Fatalf("live claim: %+v %v", r2, err)
	}
	if _, err := e.raw.ExecContext(e.ctx, "UPDATE extraction_applies SET claim_expires_at=?", pastTS); err != nil {
		t.Fatal(err)
	}
	r3 := e.applyOK(e.applier("ap2", b), we)
	if b.intents != 0 {
		t.Fatalf("an existing intent must be loaded as is, RecordApplyIntent was called %d times", b.intents)
	}
	if len(r3.ApplyIDs) != 1 || r3.ApplyIDs[0] != r.ApplyIDs[0] || e.applyCounts().beliefs != 1 || e.gen.count() != gens {
		t.Fatalf("takeover %+v counts %+v", r3, e.applyCounts())
	}
}

func TestB3_ApplyStaleStopsAndIsNotRetried(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good", "good")
	h := &hookApply{ApplyStore: e.st}
	h.beforeGuarded = func() error { e.deny(conv); return nil } // the source is revoked between intent and commit
	r, err := e.applier("ap1", h).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyStale || r.Reason != model.ReasonGuardSourceDenied || len(r.ApplyIDs) != 1 {
		t.Fatalf("stale: %+v %v", r, err)
	}
	e.deny() // rights are back
	if c := e.applyCounts(); c.beliefs != 0 || c.committed != 0 || c.applies != 1 {
		t.Fatalf("stop at the first unit, nothing written: %+v", c)
	}
	if st := e.count("SELECT count(*) FROM extraction_applies WHERE state='stale' AND reason=?", string(model.ReasonGuardSourceDenied)); st != 1 {
		t.Fatal("the stale outcome must be recorded under the fence")
	}
	// no retry: the stale unit keeps the window incomplete, nothing is rebuilt
	h2 := &hookApply{ApplyStore: e.st}
	r2, err := e.applier("ap2", h2).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r2.Disposition != ApplyStale || h2.guarded != 0 || e.applyCounts().applies != 1 || e.gen.count() != gens {
		t.Fatalf("second run: %+v %v guarded=%d", r2, err, h2.guarded)
	}
}

func TestB3_ApplyCommittedUnitIsVerifiedByReplay(t *testing.T) {
	e := newEnv(t, false)
	we, gens := e.mappedWindow(0, "good")
	e.applyOK(e.applier("ap1", e.st), we)
	// a second run verifies the committed unit by replay (no intent is rebuilt)
	h := &hookApply{ApplyStore: e.st}
	e.applyOK(e.applier("ap2", h), we)
	if h.intents != 0 {
		t.Fatalf("RecordApplyIntent called %d times for a committed unit", h.intents)
	}
	// a missing receipt is a hole, never "skip + Complete"
	if _, err := e.raw.ExecContext(e.ctx, "DELETE FROM request_receipts WHERE request_id LIKE 'xa2:%'"); err != nil {
		t.Fatal(err)
	}
	before := e.applyCounts()
	r, err := e.applier("ap3", e.st).ApplyWindow(e.ctx, e.job.ID, we)
	if err != nil || r.Disposition != ApplyHole || r.Reason != model.ReasonApplyPartial {
		t.Fatalf("damaged linkage: %+v %v", r, err)
	}
	if e.applyCounts() != before || e.gen.count() != gens {
		t.Fatal("a verification must not write or generate")
	}
	_ = errors.Is
}
