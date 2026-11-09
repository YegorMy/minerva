package sqlite

import (
	"context"
	"errors"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/policy"
)

// Regression tests for the M1a.1b peer review (RFC-014-m1a1b-7691c70-review-sol).

func TestReviseRejectsForeignNestedSpace(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e1")))
	r := narrowRequest(a.Ref, "rev")
	r.Writes[0].SpaceID = "other-space"
	if !errors.Is(r.Validate(), model.ErrInvalid) {
		t.Fatal("invalid fixture")
	}
	before := allWatermarks(t, f.s)
	if _, err := f.s.Revise(f.ctx, owner, r); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	if got := count(t, f.s, "SELECT current_revision FROM beliefs WHERE id=?", a.Ref.ID); got != 1 {
		t.Fatalf("head moved to %d", got)
	}
	if allWatermarks(t, f.s) != before {
		t.Fatal("watermarks moved")
	}
	// Empty and equal nested spaces stay valid.
	r2 := narrowRequest(a.Ref, "rev-eq")
	r2.Writes[0].SpaceID = "a"
	if _, err := f.s.Revise(f.ctx, owner, r2); err != nil {
		t.Fatalf("equal nested space: %v", err)
	}
}

func TestReviseRespectsPerBeliefWriteGate(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e1")))
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.MemoryWrite && r.ObjectID == a.Ref.ID {
			return errors.New("protected belief")
		}
		return nil
	}))
	if _, err := f.s.Remember(f.ctx, owner, bw(a.Ref.ID, 1, "direct", model.StatusActive, ev("a/e1"))); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("direct write must be denied: %v", err)
	}
	before := allWatermarks(t, f.s)
	if _, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "batched")); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("batch bypassed the object write gate: %v", err)
	}
	if got := count(t, f.s, "SELECT current_revision FROM beliefs WHERE id=?", a.Ref.ID); got != 1 {
		t.Fatalf("head moved to %d", got)
	}
	if n := count(t, f.s, "SELECT count(*) FROM corrections"); n != 0 {
		t.Fatalf("correction stored: %d", n)
	}
	if allWatermarks(t, f.s) != before {
		t.Fatal("watermarks moved")
	}
}

// A denied correction target is refused even when the nested write for it is allowed.
func TestReviseRespectsTargetWriteGate(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e1")))
	r := narrowRequest(a.Ref, "rev")
	// Gate denies MemoryWrite only for an unrelated second belief that is a target-only object.
	b := mustRemember(t, f, bw("", 0, "b", model.StatusActive, ev("a/e2")))
	f.reopenGate(policy.GateFunc(func(_ context.Context, q policy.Request) error {
		if q.Operation == policy.MemoryWrite && q.ObjectID == b.Ref.ID {
			return errors.New("protected target")
		}
		return nil
	}))
	r.Correction.Targets = append(r.Correction.Targets, b.Ref)
	before := allWatermarks(t, f.s)
	if _, err := f.s.Revise(f.ctx, owner, r); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("protected target: want ErrDenied, got %v", err)
	}
	if allWatermarks(t, f.s) != before {
		t.Fatal("watermarks moved")
	}
}

func TestQuarantinedCorrectionCannotAcknowledge(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, ev("a/e2")))
	r := narrowRequest(a.Ref, "rev", ev("a/e1"))
	r.Writes[0].Evidence = []model.EvidenceRef{ev("a/e2")}
	cr, err := f.s.Revise(f.ctx, owner, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	if count(t, f.s, "SELECT quarantined FROM corrections WHERE id=?", cr.Correction.ID) != 1 {
		t.Fatal("correction not quarantined")
	}
	if count(t, f.s, "SELECT quarantined FROM beliefs WHERE id=?", a.Ref.ID) != 0 {
		t.Fatal("unrelated live target quarantined")
	}
	w := bw("", 0, "plain", model.StatusActive, ev("a/e2"))
	if plain := mustRemember(t, f, w); plain.Status != model.StatusCandidate {
		t.Fatalf("guard missing: %+v", plain)
	}
	w.RequestID = "acked"
	w.Acknowledges = []model.MemoryRef{cr.Correction}
	if got, err := f.s.Remember(f.ctx, owner, w); !errors.Is(err, model.ErrDeleted) {
		t.Fatalf("unavailable correction acknowledged; receipt=%+v err=%v", got, err)
	}
	if n := count(t, f.s, "SELECT count(*) FROM correction_guard WHERE correction_id=?", cr.Correction.ID); n == 0 {
		t.Fatal("guard rows removed")
	}
}
