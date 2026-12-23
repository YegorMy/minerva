package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// These tests run through a Go overlay; the reviewed worktree is unchanged.
func TestSolSameOutputIndependentDependencies(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-sol-sha", metBudget(1000, 4))
	payload := []byte(`{"items":[]}`)
	for i, event := range []string{"a/e1", "a/e2"} {
		we := j.work(j.s, pa, r, i+1)
		id := "sol-" + event
		req := j.admitReq(r, we, id, 10)
		req.Guard = guardFor(r, we, event)
		cl, err := j.s.AdmitAndClaimFenced(j.ctx, pa, processingFence(t, j.s, r.ID), req)
		if err != nil {
			t.Fatal(err)
		}
		out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult(id, payload, 2), payload, cl.Token)
		if err != nil || !out.Accepted {
			t.Errorf("independent output %d: accepted=%v err=%v", i+1, out.Accepted, err)
			continue
		}
		if selected, err := j.s.SelectOutput(j.ctx, pa, we, id, shaOf(payload), cl.Token); err != nil || !selected {
			t.Fatal(selected, err)
		}
	}
	lt := totals(t, j, j.s, pa, r.LedgerID)
	if lt.MeteredPicoUSD != 4 || lt.OpenReservedPico != 0 {
		t.Errorf("both completed calls must be accounted: %+v", lt)
	}
}

func TestSolSameJobLeaseTakeoverFencesAccepted(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-sol-same-job", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	c := j.mustClaim(j.s, pa, r, we, "sol-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("sol-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	j.expire(r.ID)
	h := j.handle()
	if _, err := h.AcquireProcessingLease(j.ctx, pa, r.ID, "replacement-owner", time.Hour); err != nil {
		t.Fatal(err)
	}
	tok, err := h.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h, r.ID), we)
	if err != nil {
		t.Fatal(err)
	}
	if tok <= c.Token {
		t.Errorf("takeover reused old claim fence: old=%d new=%d", c.Token, tok)
	}
	selected, err := j.s.SelectOutput(j.ctx, pa, we, "sol-a", shaOf(payload), c.Token)
	if selected || !errors.Is(err, model.ErrStale) {
		t.Errorf("old executor selected after takeover: selected=%v err=%v", selected, err)
	}
}

func TestSolNewEpochCannotEvictLiveAccepted(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-sol-epoch", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	c := j.mustClaim(j.s, pa, r, we, "sol-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("sol-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.NewEpoch(j.ctx, pa, we.WorkKey, model.ReasonGuardSourceChanged, ""); !errors.Is(err, model.ErrConflict) {
		t.Errorf("new epoch evicted a live accepted claim: %v", err)
	}
	if n := j.count("SELECT current_epoch FROM extraction_work WHERE work_key=?", we.WorkKey); n != 1 {
		t.Errorf("live accepted epoch superseded: current=%d", n)
	}
}

func TestSolRevokedSourceStillAccountsResult(t *testing.T) {
	j := newJFX(t)
	revoked := false
	j.s.Close()
	j.open(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if revoked && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("revoked")
		}
		return nil
	}))
	r := j.job(j.s, pa, "L-sol-revoke", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	c := j.mustClaim(j.s, pa, r, we, "sol-a", 10)
	revoked = true
	payload := []byte(`{"quote":"E1 recognisable text alpha"}`)
	out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("sol-a", payload, 2), payload, c.Token)
	if out.Accepted {
		t.Error("revoked result became accepted")
	}
	lt := totals(t, j, j.s, pa, r.LedgerID)
	if lt.MeteredPicoUSD != 2 || lt.OpenReservedPico != 0 {
		t.Errorf("lost measured cost on source denial: outcome=%+v err=%v totals=%+v", out, err, lt)
	}
	if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE body IS NOT NULL"); n != 0 {
		t.Errorf("stored revoked body: %d", n)
	}
}

func TestSolLiveAcceptedClaimCannotBeTakenByNewAttempt(t *testing.T) {
	j := newJFX(t)
	h := j.handle()
	b := metBudget(1000, 4)
	r1 := j.job(j.s, pa, "L-sol-live", b)
	r2 := j.job(h, pa, "L-sol-live", b)
	we := j.work(j.s, pa, r1, 1)
	j.work(h, pa, r2, 1)
	c := j.mustClaim(j.s, pa, r1, we, "sol-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("sol-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h, r2.ID), we); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("setup live reclaim refusal: %v", err)
	}
	if _, err := j.claim(h, pa, r2, we, "sol-b", 10); !errors.Is(err, model.ErrConflict) {
		t.Errorf("fresh attempt bypassed live-holder reclaim refusal: %v", err)
	}
	if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
		t.Errorf("unnecessary provider attempt persisted: %d", n)
	}
	if selected, err := j.s.SelectOutput(j.ctx, pa, we, "sol-a", shaOf(payload), c.Token); err != nil || !selected {
		t.Errorf("live original holder lost selection: %v %v", selected, err)
	}
}

// ---- additional regressions for the review's narrow acceptance (R1-R4)

func TestSolR1DeletionIsPerLogicalCopy(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-sol-r1del", metBudget(1000, 4))
	payload := []byte(`{"items":[]}`)
	var wes [2]model.WorkEpoch
	for i, event := range []string{"a/e1", "a/e2"} {
		we := j.work(j.s, pa, r, i+1)
		id := "r1del-" + event
		req := j.admitReq(r, we, id, 10)
		req.Guard = guardFor(r, we, event)
		cl, err := j.s.AdmitAndClaimFenced(j.ctx, pa, processingFence(t, j.s, r.ID), req)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult(id, payload, 2), payload, cl.Token); err != nil || !out.Accepted {
			t.Fatalf("accept %d: %+v %v", i, out, err)
		}
		if ok, err := j.s.SelectOutput(j.ctx, pa, we, id, shaOf(payload), cl.Token); err != nil || !ok {
			t.Fatal(ok, err)
		}
		wes[i] = we
	}
	if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE sha256=?", shaOf(payload)); n != 2 {
		t.Fatalf("want two logical copies, got %d", n)
	}
	// narrowed or widened closures on the shared bytes stay refused
	bad := model.ArtifactBlob{SHA256: shaOf(payload), SpaceID: "a", Principal: pa.Principal, Kind: artifactOutput, Body: payload,
		SourceDeps: []model.ArtifactRoot{{Kind: "source_event", ID: "a/e1"}, {Kind: "source_event", ID: "a/e2"}}}
	if err := j.s.PutArtifact(j.ctx, pa, bad, model.EpochRoot(wes[0])); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("widened closure: %v", err)
	}
	if _, err := j.s.DeleteArtifact(j.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	if _, err := j.s.ReadArtifact(j.ctx, pa, shaOf(payload), model.EpochRoot(wes[0])); err == nil {
		t.Error("copy 1 readable after its source was deleted")
	}
	if b, err := j.s.ReadArtifact(j.ctx, pa, shaOf(payload), model.EpochRoot(wes[1])); err != nil || string(b) != string(payload) {
		t.Errorf("copy 2 must survive deletion of E1: %v", err)
	}
	// the deleted copy is not restored through the second root, nor by a repeated put
	if _, err := j.s.ReadArtifact(j.ctx, pa, shaOf(payload), model.EpochRoot(wes[0])); err == nil {
		t.Error("deleted copy came back")
	}
	if n := j.count("SELECT count(*) FROM extraction_artifacts WHERE state='live' AND body IS NOT NULL AND sha256=?", shaOf(payload)); n != 1 {
		t.Errorf("live copies after delete: %d", n)
	}
}

func TestSolR2TakeoverInvalidatesFenceBeforeReclaim(t *testing.T) {
	j := newJFX(t)
	r := j.job(j.s, pa, "L-sol-r2", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	c := j.mustClaim(j.s, pa, r, we, "r2-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("r2-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	j.expire(r.ID)
	h := j.handle()
	if _, err := h.AcquireProcessingLease(j.ctx, pa, r.ID, "new-owner", time.Hour); err != nil {
		t.Fatal(err)
	}
	// directly after takeover and before any Reclaim the old fence is already dead
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "r2-a", shaOf(payload), c.Token); sel || !errors.Is(err, model.ErrStale) {
		t.Fatalf("old fence alive before reclaim: %v %v", sel, err)
	}
	tok, err := h.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h, r.ID), we)
	if err != nil || tok <= c.Token {
		t.Fatalf("reclaim: %d %v", tok, err)
	}
	if again, err := h.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h, r.ID), we); err != nil || again != tok {
		t.Fatalf("reclaim must be idempotent in a term: %d %v", again, err)
	}
	if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
		t.Fatalf("reclaim created an attempt: %d", n)
	}
	if sel, err := h.SelectOutput(j.ctx, pa, we, "r2-a", shaOf(payload), tok); err != nil || !sel {
		t.Fatalf("new owner select: %v %v", sel, err)
	}
	// a replay of the completed select stays valid
	if sel, err := h.SelectOutput(j.ctx, pa, we, "r2-a", shaOf(payload), tok); err != nil || !sel {
		t.Fatalf("select replay: %v %v", sel, err)
	}
}

func TestSolR3HolderReleaseAndRejectedRetry(t *testing.T) {
	j := newJFX(t)
	h := j.handle()
	r := j.job(j.s, pa, "L-sol-r3", metBudget(1000, 4))
	r2 := j.job(h, pa, "L-sol-r3", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	j.work(h, pa, r2, 1)
	c := j.mustClaim(j.s, pa, r, we, "r3-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("r3-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	// a foreign job can neither dispatch, nor release, nor open a new epoch over a live accepted claim
	if err := h.ReleaseAccepted(j.ctx, pa, r2.ID, we, c.Token); !errors.Is(err, model.ErrStale) {
		t.Errorf("foreign release: %v", err)
	}
	// the holder needs the current fence to release
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, c.Token+7); !errors.Is(err, model.ErrStale) {
		t.Errorf("wrong fence release: %v", err)
	}
	if err := j.s.ReleaseAccepted(j.ctx, pa, r.ID, we, c.Token); err != nil {
		t.Fatal(err)
	}
	if sel, err := j.s.SelectOutput(j.ctx, pa, we, "r3-a", shaOf(payload), c.Token); sel || err == nil {
		t.Errorf("released claim still selects: %v %v", sel, err)
	}
	if _, err := j.s.NewEpoch(j.ctx, pa, we.WorkKey, model.ReasonGuardSourceChanged, ""); err != nil {
		t.Errorf("new epoch after explicit release: %v", err)
	}
}

func TestSolR3ExpiredHolderAcceptedNeedsReclaimNotNewAttempt(t *testing.T) {
	j := newJFX(t)
	h := j.handle()
	r := j.job(j.s, pa, "L-sol-r3x", metBudget(1000, 4))
	r2 := j.job(h, pa, "L-sol-r3x", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	j.work(h, pa, r2, 1)
	c := j.mustClaim(j.s, pa, r, we, "r3x-a", 10)
	payload := []byte(`{"items":[]}`)
	if _, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("r3x-a", payload, 2), payload, c.Token); err != nil {
		t.Fatal(err)
	}
	j.expire(r.ID)
	if _, err := j.claim(h, pa, r2, we, "r3x-b", 10); !errors.Is(err, model.ErrConflict) {
		t.Errorf("new paid attempt over a recoverable accepted result: %v", err)
	}
	tok, err := h.ReclaimAcceptedFenced(j.ctx, pa, processingFence(t, h, r2.ID), we)
	if err != nil || tok <= c.Token {
		t.Fatalf("reclaim by b: %d %v", tok, err)
	}
	if sel, err := h.SelectOutput(j.ctx, pa, we, "r3x-a", shaOf(payload), tok); err != nil || !sel {
		t.Fatalf("b select: %v %v", sel, err)
	}
	if n := j.count("SELECT count(*) FROM extraction_attempts"); n != 1 {
		t.Errorf("provider attempts: %d", n)
	}
}

func TestSolR4RevokedSourceAccountsOnceAndReplays(t *testing.T) {
	j := newJFX(t)
	revoked := false
	j.s.Close()
	j.open(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if revoked && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("revoked")
		}
		return nil
	}))
	r := j.job(j.s, pa, "L-sol-r4", metBudget(1000, 4))
	we := j.work(j.s, pa, r, 1)
	c := j.mustClaim(j.s, pa, r, we, "r4-a", 10)
	revoked = true
	payload := []byte(`{"quote":"E1 recognisable text alpha"}`)
	for i := 0; i < 2; i++ {
		out, err := j.s.AcceptAttemptResult(j.ctx, pa, okResult("r4-a", payload, 2), payload, c.Token)
		if err != nil || out.Accepted || out.Disposition != model.ReasonGuardSourceDenied || out.Replayed != (i == 1) {
			t.Fatalf("accept #%d: %+v %v", i, out, err)
		}
	}
	lt := totals(t, j, j.s, pa, r.LedgerID)
	if lt.MeteredPicoUSD != 2 || lt.OpenReservedPico != 0 {
		t.Errorf("totals %+v", lt)
	}
	if st := j.str("SELECT status FROM extraction_attempts WHERE id='r4-a'"); st != "ok" {
		t.Errorf("attempt status %q", st)
	}
	if n := j.count("SELECT count(*) FROM extraction_ledger WHERE kind='settle'"); n != 1 {
		t.Errorf("settle rows %d", n)
	}
}
