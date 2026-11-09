package sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/model"
	"aluna/minerva/policy"
)

const textE1 = "I like dark theme in editors"

func bfx(t *testing.T) *fx {
	t.Helper()
	f := newFx(t)
	f.imp("a", "art1", map[string][]string{"e1": {textE1}})
	f.imp("a", "art2", map[string][]string{"e2": {"unrelated second event"}})
	return f
}

func span(event string, start, end int) model.EvidenceRef {
	return model.EvidenceRef{Span: &model.SpanRef{EventID: event, Revision: 1, PartIndex: 0, Start: start, End: end}}
}

func ev(event string) model.EvidenceRef {
	return model.EvidenceRef{Event: &model.SourceRef{EventID: event, Revision: 1}}
}

func bw(id string, exp int64, req, status string, evidence ...model.EvidenceRef) model.BeliefWrite {
	return model.BeliefWrite{SpaceID: "a", ID: id, ExpectedRevision: exp, RequestID: req, Statement: "stmt " + req,
		RecordKind: model.RecordFact, Basis: model.BasisReported, Status: status, Evidence: evidence}
}

func mustRemember(t *testing.T, f *fx, w model.BeliefWrite) model.BeliefReceipt {
	t.Helper()
	r, err := f.s.Remember(f.ctx, owner, w)
	if err != nil {
		t.Fatalf("remember %s: %v", w.RequestID, err)
	}
	return r
}

func TestRememberCASIdempotencyAndReopen(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "r1", model.StatusActive, span("a/e1", 0, 10))
	r1 := mustRemember(t, f, w)
	if r1.Replayed || r1.Status != model.StatusActive || r1.Ref.Revision != 1 {
		t.Fatalf("first receipt %+v", r1)
	}
	wm := allWatermarks(t, f.s)
	if wm[2] != 1 {
		t.Fatalf("memory watermark %v", wm)
	}
	for round := 0; round < 2; round++ {
		r, err := f.s.Remember(f.ctx, owner, w)
		if err != nil || !r.Replayed || r.Ref != r1.Ref || r.Status != r1.Status {
			t.Fatalf("round %d replay %+v %v", round, r, err)
		}
		if got := allWatermarks(t, f.s); got != wm {
			t.Fatalf("replay moved watermarks %v -> %v", wm, got)
		}
		d := w
		d.Statement = "another statement"
		_, err = f.s.Remember(f.ctx, owner, d)
		is(t, err, model.ErrConflict, "different payload same key")
		// Same key under another scheme (legacy) conflicts too.
		_, err = f.s.WriteMemory(f.ctx, owner, model.MemoryWrite{SpaceID: "a", Kind: "note", Status: "active", Statement: "x", RequestID: "r1"})
		is(t, err, model.ErrConflict, "legacy scheme on belief key")
		f.reopen()
	}
	// CAS: stale expected revision gets the current head.
	w2 := bw(r1.Ref.ID, 1, "r2", model.StatusActive, span("a/e1", 0, 10))
	r2 := mustRemember(t, f, w2)
	if r2.Ref.Revision != 2 {
		t.Fatalf("rev2 %+v", r2)
	}
	_, err := f.s.Remember(f.ctx, owner, bw(r1.Ref.ID, 1, "r3", model.StatusActive, span("a/e1", 0, 10)))
	var ce *model.ConflictError
	if !errors.As(err, &ce) || !errors.Is(err, model.ErrConflict) || ce.Current.Revision != 2 || ce.Current.ID != r1.Ref.ID {
		t.Fatalf("cas conflict: %v", err)
	}
	f.reopen()
	r, err := f.s.Remember(f.ctx, owner, w2)
	if err != nil || !r.Replayed || r.Ref != r2.Ref {
		t.Fatalf("replay after reopen %+v %v", r, err)
	}
	if n := count(t, f.s, "SELECT current_revision FROM beliefs WHERE id=?", r1.Ref.ID); n != 2 {
		t.Fatalf("head %d", n)
	}
	// Author comes from the principal, never from the request.
	var author string
	if err := f.s.db.QueryRow("SELECT author FROM belief_revisions WHERE belief_id=? AND revision=1", r1.Ref.ID).Scan(&author); err != nil || author != "owner" {
		t.Fatalf("author %q %v", author, err)
	}
}

func TestRememberReplayRechecksDeletionAndAccess(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "r1", model.StatusActive, span("a/e1", 0, 10))
	r1 := mustRemember(t, f, w)
	deny := false
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("no")
		}
		return nil
	}))
	deny = true
	_, err := f.s.Remember(f.ctx, owner, w)
	is(t, err, model.ErrDenied, "replay with denied root")
	deny = false
	if r, err := f.s.Remember(f.ctx, owner, w); err != nil || !r.Replayed || r.Ref != r1.Ref {
		t.Fatalf("replay %+v %v", r, err)
	}
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Remember(f.ctx, owner, w)
	is(t, err, model.ErrDeleted, "replay after delete")
}

func TestInferredWithDirectEvidenceAndEventLevelNeverSpan(t *testing.T) {
	f := bfx(t)
	w := bw("", 0, "inf", model.StatusActive, span("a/e1", 0, 10))
	w.Basis = model.BasisInferred
	r := mustRemember(t, f, w)
	if r.Status != model.StatusActive {
		t.Fatalf("%+v", r)
	}
	if n := count(t, f.s, "SELECT count(*) FROM belief_premises WHERE belief_id=?", r.Ref.ID); n != 0 {
		t.Fatal("premises invented")
	}
	we := bw("", 0, "evt", model.StatusActive, ev("a/e2"))
	re := mustRemember(t, f, we)
	if n := count(t, f.s, "SELECT count(*) FROM belief_evidence WHERE belief_id=? AND part_index IS NULL AND utf8_start IS NULL AND utf8_end IS NULL AND event_id='a/e2'", re.Ref.ID); n != 1 {
		t.Fatalf("event-level evidence became a span: %d", n)
	}
	var body string
	if err := f.s.db.QueryRow("SELECT body FROM belief_revisions WHERE belief_id=?", re.Ref.ID).Scan(&body); err != nil || strings.Contains(body, "utf8_start") || !strings.Contains(body, `"event"`) {
		t.Fatalf("body %s %v", body, err)
	}
	// Exact revision is required: revision 0 is never "current".
	bad := bw("", 0, "rev0", model.StatusActive, model.EvidenceRef{Event: &model.SourceRef{EventID: "a/e2"}})
	_, err := f.s.Remember(f.ctx, owner, bad)
	is(t, err, model.ErrInvalid, "event revision 0")
	// A span outside the stored part is refused by Extract.
	_, err = f.s.Remember(f.ctx, owner, bw("", 0, "far", model.StatusActive, span("a/e1", 0, 10000)))
	is(t, err, model.ErrInvalid, "span beyond part")
}

func TestPremiseCycleRejected(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, span("a/e1", 0, 10)))
	b := bw("", 0, "b", model.StatusActive)
	b.Basis = model.BasisInferred
	b.Premises = []model.MemoryRef{a.Ref}
	rb := mustRemember(t, f, b)
	// A revision 2 that rests on B, which rests on A: a cycle on the belief level.
	a2 := bw(a.Ref.ID, 1, "a2", model.StatusActive, span("a/e1", 0, 10))
	a2.Basis = model.BasisInferred
	a2.Premises = []model.MemoryRef{rb.Ref}
	_, err := f.s.Remember(f.ctx, owner, a2)
	is(t, err, model.ErrInvalid, "premise cycle")
	if n := count(t, f.s, "SELECT current_revision FROM beliefs WHERE id=?", a.Ref.ID); n != 1 {
		t.Fatal("cycle write stored")
	}
	// Nonexistent premise revision.
	b2 := b
	b2.RequestID = "b2"
	b2.Premises = []model.MemoryRef{{Kind: model.RefBelief, ID: a.Ref.ID, Revision: 9}}
	_, err = f.s.Remember(f.ctx, owner, b2)
	is(t, err, model.ErrNotFound, "premise revision missing")
}

func TestCrossSpaceReferencesAreDeniedWithoutLeak(t *testing.T) {
	f := bfx(t)
	f.imp("b", "artb", map[string][]string{"eb": {"space b private text"}})
	bw0 := model.BeliefWrite{SpaceID: "b", RequestID: "rb", Statement: "b belief", RecordKind: model.RecordFact, Basis: model.BasisReported, Status: model.StatusActive, Evidence: []model.EvidenceRef{span("b/eb", 0, 5)}}
	rb, err := f.s.Remember(f.ctx, owner, bw0)
	if err != nil {
		t.Fatal(err)
	}
	// Evidence of another space.
	_, err = f.s.Remember(f.ctx, owner, bw("", 0, "x1", model.StatusActive, span("b/eb", 0, 5)))
	is(t, err, model.ErrDenied, "cross-space evidence")
	// Premise of another space.
	p := bw("", 0, "x2", model.StatusActive)
	p.Basis = model.BasisInferred
	p.Premises = []model.MemoryRef{rb.Ref}
	_, err = f.s.Remember(f.ctx, owner, p)
	is(t, err, model.ErrDenied, "cross-space premise")
	// Acknowledging a correction of another space.
	cr, err := f.s.Revise(f.ctx, owner, model.ReviseRequest{SpaceID: "b", RequestID: "cb", Correction: model.CorrectionWrite{
		Targets: []model.MemoryRef{rb.Ref}, Rejected: "no", Outcome: model.OutcomeRetracted},
		Writes: []model.BeliefWrite{{ID: rb.Ref.ID, ExpectedRevision: 1, Statement: "gone", RecordKind: model.RecordFact, Basis: model.BasisUnsupported, Status: model.StatusRetracted}}})
	if err != nil {
		t.Fatal(err)
	}
	ack := bw("", 0, "x3", model.StatusActive, span("a/e1", 0, 3))
	ack.Acknowledges = []model.MemoryRef{cr.Correction}
	_, err = f.s.Remember(f.ctx, owner, ack)
	is(t, err, model.ErrDenied, "cross-space acknowledge")
	// A scoped caller sees the same denial for objects that do not exist at all.
	scoped := model.Auth{Principal: "scoped", Spaces: []string{"a"}, Writable: true}
	for i, ref := range []model.EvidenceRef{span("b/eb", 0, 5), span("nope/ev", 0, 5)} {
		_, err = f.s.Remember(f.ctx, scoped, bw("", 0, fmt.Sprintf("s%d", i), model.StatusActive, ref))
		is(t, err, model.ErrDenied, "scoped caller evidence")
	}
	ack.RequestID = "x4"
	ack.Acknowledges = []model.MemoryRef{{Kind: model.RefCorrection, ID: "cor-nonexistent", Revision: 1}}
	_, err = f.s.Remember(f.ctx, scoped, ack)
	is(t, err, model.ErrDenied, "scoped unknown acknowledge")
	_, err = f.s.Remember(f.ctx, owner, ack)
	is(t, err, model.ErrNotFound, "owner unknown acknowledge")
	// A scoped caller may not write into space b at all.
	_, err = f.s.Remember(f.ctx, scoped, bw0)
	is(t, err, model.ErrDenied, "scoped caller other space")
}

func narrowRequest(a model.MemoryRef, req string, anchors ...model.EvidenceRef) model.ReviseRequest {
	scope := model.Scope{Note: "editors only"}
	return model.ReviseRequest{SpaceID: "a", RequestID: req,
		Correction: model.CorrectionWrite{Targets: []model.MemoryRef{a}, Anchors: anchors, Rejected: "dark theme everywhere", Outcome: model.OutcomeNarrowed, Scope: &scope},
		Writes: []model.BeliefWrite{{ID: a.ID, ExpectedRevision: a.Revision, Statement: "dark theme in editors", RecordKind: model.RecordPreference,
			Basis: model.BasisReported, Status: model.StatusActive, Scope: scope, Evidence: []model.EvidenceRef{span("a/e1", 0, 10)}}}}
}

func TestDarkThemeGuard(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "A", model.StatusActive, span("a/e1", 0, 10)))
	// Dependent inferred belief D resting only on A (before the correction).
	d := bw("", 0, "D", model.StatusActive)
	d.Basis = model.BasisInferred
	d.Premises = []model.MemoryRef{a.Ref}
	rd := mustRemember(t, f, d)
	before := allWatermarks(t, f.s)
	cr, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "rev1", span("a/e1", 0, 10)))
	if err != nil {
		t.Fatal(err)
	}
	if cr.Correction.Kind != model.RefCorrection || cr.Correction.Revision != 1 || len(cr.Resulting) != 1 || cr.Resulting[0].Revision != 2 || cr.Invalidated != 1 {
		t.Fatalf("correction receipt %+v", cr)
	}
	after := allWatermarks(t, f.s)
	if after[2] != before[2]+1 || after[1] != before[1]+1 {
		t.Fatalf("watermarks memory/control %v -> %v", before, after)
	}
	if rep, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "rev1", span("a/e1", 0, 10))); err != nil || !rep.Replayed || rep.Correction != cr.Correction {
		t.Fatalf("revise replay %+v %v", rep, err)
	}
	if got := allWatermarks(t, f.s); got != after {
		t.Fatalf("revise replay moved watermarks %v -> %v", after, got)
	}
	// The nested write acknowledged only this correction and kept the head active.
	if n := count(t, f.s, "SELECT count(*) FROM belief_revisions WHERE belief_id=? AND revision=2 AND status='active'", a.Ref.ID); n != 1 {
		t.Fatal("narrowed head not active")
	}
	if n := count(t, f.s, "SELECT count(*) FROM correction_guard WHERE correction_id=? AND event_revision=1", cr.Correction.ID); n < 1 {
		t.Fatal("guard rows missing event revision")
	}

	// Re-extraction with other wording citing an overlapping span, no Acknowledges: candidate.
	re := bw("", 0, "re1", model.StatusActive, span("a/e1", 2, 8))
	re.Statement = "user prefers dark mode"
	r1 := mustRemember(t, f, re)
	if r1.Status != model.StatusCandidate || len(r1.ForcedCandidate) != 1 || r1.ForcedCandidate[0] != cr.Correction {
		t.Fatalf("expected forced candidate, got %+v", r1)
	}
	// Same with Acknowledges: active.
	re2 := bw("", 0, "re2", model.StatusActive, span("a/e1", 2, 8))
	re2.Acknowledges = []model.MemoryRef{cr.Correction}
	if r := mustRemember(t, f, re2); r.Status != model.StatusActive || len(r.ForcedCandidate) != 0 {
		t.Fatalf("acknowledged write %+v", r)
	}
	// Acknowledges is part of the digest.
	_, err = f.s.Remember(f.ctx, owner, re)
	if err != nil {
		t.Fatalf("replay re1: %v", err)
	}
	re1ack := re
	re1ack.Acknowledges = []model.MemoryRef{cr.Correction}
	_, err = f.s.Remember(f.ctx, owner, re1ack)
	is(t, err, model.ErrConflict, "acknowledges change the digest")
	// A disjoint span of the same part does not overlap: active.
	if r := mustRemember(t, f, bw("", 0, "far", model.StatusActive, span("a/e1", 15, 20))); r.Status != model.StatusActive {
		t.Fatalf("disjoint span %+v", r)
	}
	// Event-level evidence of the same event overlaps.
	if r := mustRemember(t, f, bw("", 0, "evlvl", model.StatusActive, ev("a/e1"))); r.Status != model.StatusCandidate {
		t.Fatalf("event-level %+v", r)
	}
	// An unrelated event is not guarded.
	if r := mustRemember(t, f, bw("", 0, "other", model.StatusActive, span("a/e2", 0, 5))); r.Status != model.StatusActive {
		t.Fatalf("other event %+v", r)
	}
	// Terminal request under an unacknowledged guard is refused, and nothing is written.
	nb := count(t, f.s, "SELECT count(*) FROM beliefs")
	wmBefore := allWatermarks(t, f.s)
	for _, st := range []string{model.StatusRetracted, model.StatusArchived, model.StatusExpired, model.StatusSuperseded} {
		_, err = f.s.Remember(f.ctx, owner, bw("", 0, "term-"+st, st, span("a/e1", 1, 4)))
		is(t, err, model.ErrConflict, "terminal under guard "+st)
	}
	if count(t, f.s, "SELECT count(*) FROM beliefs") != nb || allWatermarks(t, f.s) != wmBefore {
		t.Fatal("refused terminal write left a trace")
	}
	// Terminal with acknowledgement is fine.
	tw := bw("", 0, "term-ok", model.StatusArchived, span("a/e1", 1, 4))
	tw.Acknowledges = []model.MemoryRef{cr.Correction}
	if r := mustRemember(t, f, tw); r.Status != model.StatusArchived {
		t.Fatalf("%+v", r)
	}
	// Inferred write with only a premise on a guarded belief is caught by the root closure.
	inf := bw("", 0, "inf", model.StatusActive)
	inf.Basis = model.BasisInferred
	inf.Premises = []model.MemoryRef{a.Ref}
	if r := mustRemember(t, f, inf); r.Status != model.StatusCandidate || len(r.ForcedCandidate) != 1 {
		t.Fatalf("inferred bypassed the guard: %+v", r)
	}
	// Premise through two hops (D rests on A).
	inf2 := bw("", 0, "inf2", model.StatusActive)
	inf2.Basis = model.BasisInferred
	inf2.Premises = []model.MemoryRef{rd.Ref}
	if r := mustRemember(t, f, inf2); r.Status != model.StatusCandidate {
		t.Fatalf("two-hop closure: %+v", r)
	}
	// Legacy WriteMemory overlapping the guard does not come back active.
	lw := model.MemoryWrite{SpaceID: "a", Kind: "fact", Status: "active", Statement: "legacy dark theme", Refs: []model.SourceRef{{EventID: "a/e1", Revision: 1}}, RequestID: "leg1"}
	m, err := f.s.WriteMemory(f.ctx, owner, lw)
	if err != nil || m.Status != "candidate" {
		t.Fatalf("legacy overlap %+v %v", m, err)
	}
	wm := allWatermarks(t, f.s)
	again, err := f.s.WriteMemory(f.ctx, owner, lw)
	if err != nil || again.ID != m.ID || again.Revision != m.Revision || again.Status != "candidate" {
		t.Fatalf("legacy replay %+v %v", again, err)
	}
	if allWatermarks(t, f.s) != wm {
		t.Fatal("legacy replay moved watermarks")
	}
	lw.RequestID, lw.Status = "leg2", "archived"
	_, err = f.s.WriteMemory(f.ctx, owner, lw)
	is(t, err, model.ErrConflict, "legacy terminal under guard")
	lw.RequestID, lw.Status, lw.Refs = "leg3", "active", []model.SourceRef{{EventID: "a/e2", Revision: 1}}
	if m, err := f.s.WriteMemory(f.ctx, owner, lw); err != nil || m.Status != "active" {
		t.Fatalf("legacy unrelated %+v %v", m, err)
	}
	// Everything survives a reopen.
	f.reopen()
	if r, err := f.s.Remember(f.ctx, owner, re); err != nil || !r.Replayed || r.Status != model.StatusCandidate || len(r.ForcedCandidate) != 1 {
		t.Fatalf("replay after reopen %+v %v", r, err)
	}
}

func TestReviseOutcomeMismatchRollsBackEverything(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "A", model.StatusActive, span("a/e1", 0, 10)))
	c0, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "c0", span("a/e1", 0, 10)))
	if err != nil {
		t.Fatal(err)
	}
	head := model.MemoryRef{Kind: model.RefBelief, ID: a.Ref.ID, Revision: 2}
	mk := func(req string, ack ...model.MemoryRef) model.ReviseRequest {
		return model.ReviseRequest{SpaceID: "a", RequestID: req,
			Correction: model.CorrectionWrite{Targets: []model.MemoryRef{head}, Rejected: "maybe not", Outcome: model.OutcomeUncertain},
			Writes: []model.BeliefWrite{
				{ID: head.ID, ExpectedRevision: 2, Statement: "disputed now", RecordKind: model.RecordFact, Basis: model.BasisReported, Status: model.StatusDisputed,
					Evidence: []model.EvidenceRef{span("a/e1", 0, 10)}, Acknowledges: ack},
				{Statement: "side belief", RecordKind: model.RecordNote, Basis: model.BasisUnsupported, Status: model.StatusActive},
			}}
	}
	nBeliefs := count(t, f.s, "SELECT count(*) FROM beliefs")
	nRevs := count(t, f.s, "SELECT count(*) FROM belief_revisions")
	wm := allWatermarks(t, f.s)
	// The head write overlaps c0 unacknowledged: forced candidate, but the outcome needs disputed.
	_, err = f.s.Revise(f.ctx, owner, mk("c1"))
	is(t, err, model.ErrConflict, "outcome mismatch after guard")
	if count(t, f.s, "SELECT count(*) FROM corrections") != 1 || count(t, f.s, "SELECT count(*) FROM beliefs") != nBeliefs ||
		count(t, f.s, "SELECT count(*) FROM belief_revisions") != nRevs || count(t, f.s, "SELECT count(*) FROM request_receipts WHERE request_id='c1'") != 0 ||
		count(t, f.s, "SELECT count(*) FROM correction_targets") != 1 || allWatermarks(t, f.s) != wm {
		t.Fatal("rollback left a trace")
	}
	// Acknowledging c0 explicitly makes it work.
	cr, err := f.s.Revise(f.ctx, owner, mk("c1", c0.Correction))
	if err != nil || len(cr.Resulting) != 2 {
		t.Fatalf("%+v %v", cr, err)
	}
	if count(t, f.s, "SELECT count(*) FROM belief_revisions WHERE belief_id=? AND revision=3 AND status='disputed'", head.ID) != 1 {
		t.Fatal("head not disputed")
	}
	// A stale target is a ConflictError carrying the head.
	_, err = f.s.Revise(f.ctx, owner, mk("c2", c0.Correction))
	var ce *model.ConflictError
	if !errors.As(err, &ce) || ce.Current.Revision != 3 {
		t.Fatalf("stale target: %v", err)
	}
	// Retracting a guarded belief without acknowledgement is refused as a whole.
	head3 := model.MemoryRef{Kind: model.RefBelief, ID: head.ID, Revision: 3}
	rr := model.ReviseRequest{SpaceID: "a", RequestID: "c3", Correction: model.CorrectionWrite{Targets: []model.MemoryRef{head3}, Rejected: "wrong", Outcome: model.OutcomeRetracted},
		Writes: []model.BeliefWrite{{ID: head.ID, ExpectedRevision: 3, Statement: "x", RecordKind: model.RecordFact, Basis: model.BasisReported, Status: model.StatusRetracted, Evidence: []model.EvidenceRef{span("a/e1", 0, 10)}}}}
	_, err = f.s.Revise(f.ctx, owner, rr)
	is(t, err, model.ErrConflict, "retract under guard")
	if count(t, f.s, "SELECT count(*) FROM corrections") != 2 {
		t.Fatal("refused revise left a correction")
	}
}

// chainEEAB builds E (art1/e1) -> A (span) -> B (inferred, premise A only) and a correction
// without anchors targeting A.
func chainEAB(t *testing.T, f *fx) (a, b model.MemoryRef, corr model.MemoryRef) {
	t.Helper()
	ra := bw("", 0, "A", model.StatusActive, span("a/e1", 0, 10))
	ra.Statement = "secret statement of A"
	a = mustRemember(t, f, ra).Ref
	rb := bw("", 0, "B", model.StatusActive)
	rb.Basis = model.BasisInferred
	rb.Premises = []model.MemoryRef{a}
	rb.Statement = "secret statement of B"
	b = mustRemember(t, f, rb).Ref
	cr, err := f.s.Revise(f.ctx, owner, model.ReviseRequest{SpaceID: "a", RequestID: "corrA", Correction: model.CorrectionWrite{
		Targets: []model.MemoryRef{a}, Rejected: "secret rejected reading", Corrected: "secret corrected reading", Outcome: model.OutcomeUncertain},
		Writes: []model.BeliefWrite{{ID: a.ID, ExpectedRevision: 1, Statement: "secret statement of A r2", RecordKind: model.RecordFact, Basis: model.BasisReported, Status: model.StatusDisputed, Evidence: []model.EvidenceRef{span("a/e1", 0, 10)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if cr.Invalidated != 1 {
		t.Fatalf("invalidated %d", cr.Invalidated)
	}
	return a, b, cr.Correction
}

func exportText(t *testing.T, f *fx) (string, error) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "x.jsonl")
	if err := f.s.Export(f.ctx, owner, "a", dst); err != nil {
		if _, e := os.Lstat(dst); !os.IsNotExist(e) {
			t.Fatalf("export failed but published: %v", e)
		}
		return "", err
	}
	data, err := os.ReadFile(dst)
	return string(data), err
}

func TestTransitiveProtectionGateDenial(t *testing.T) {
	f := bfx(t)
	a, b, _ := chainEAB(t, f)
	deny := false
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if deny && r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("no")
		}
		return nil
	})
	for round := 0; round < 2; round++ {
		f.reopenGate(gate)
		deny = false
		if h, err := f.s.MemoryHistory(f.ctx, owner, b.ID); err != nil || len(h) != 1 || h[0].Statement != "secret statement of B" {
			t.Fatalf("allowed history %v %v", h, err)
		}
		txt, err := exportText(t, f)
		if err != nil || !strings.Contains(txt, `"type":"correction"`) || !strings.Contains(txt, "secret rejected reading") || !strings.Contains(txt, `"version":3`) {
			t.Fatalf("allowed export: %v %.200s", err, txt)
		}
		deny = true
		for _, id := range []string{a.ID, b.ID} {
			h, err := f.s.MemoryHistory(f.ctx, owner, id)
			is(t, err, model.ErrDenied, "history under gate denial")
			if len(h) != 0 {
				t.Fatal("text returned with denial")
			}
		}
		txt, err = exportText(t, f)
		is(t, err, model.ErrDenied, "export under gate denial")
		if txt != "" {
			t.Fatal("text exported")
		}
		// Writing on top of the denied chain is refused too.
		inf := bw("", 0, fmt.Sprintf("on-b-%d", round), model.StatusActive)
		inf.Basis = model.BasisInferred
		inf.Premises = []model.MemoryRef{b}
		_, err = f.s.Remember(f.ctx, owner, inf)
		is(t, err, model.ErrDenied, "premise with denied root")
	}
}

func TestTransitiveQuarantineOnDeleteArtifact(t *testing.T) {
	f := bfx(t)
	a, b, _ := chainEAB(t, f)
	// An unrelated belief on e2 stays readable.
	keep := mustRemember(t, f, bw("", 0, "keep", model.StatusActive, span("a/e2", 0, 5)))
	r, err := f.s.DeleteArtifact(f.ctx, owner, "art1")
	if err != nil || r.Memories != 2 {
		t.Fatalf("delete receipt %+v %v", r, err)
	}
	check := func(label string) {
		t.Helper()
		for _, id := range []string{a.ID, b.ID} {
			_, err := f.s.MemoryHistory(f.ctx, owner, id)
			is(t, err, model.ErrDeleted, label+" history")
		}
		if h, err := f.s.MemoryHistory(f.ctx, owner, keep.Ref.ID); err != nil || len(h) != 1 {
			t.Fatalf("%s keep %v %v", label, h, err)
		}
		if n := count(t, f.s, "SELECT count(*) FROM beliefs WHERE quarantined=1"); n != 2 {
			t.Fatalf("%s quarantined beliefs %d", label, n)
		}
		if n := count(t, f.s, "SELECT count(*) FROM corrections WHERE quarantined=1 AND body='{}'"); n != 1 {
			t.Fatalf("%s correction without anchors not quarantined: %d", label, n)
		}
		if n := count(t, f.s, "SELECT count(*) FROM correction_guard"); n < 1 {
			t.Fatalf("%s guard rows erased", label)
		}
		if n := count(t, f.s, "SELECT count(*) FROM belief_revisions WHERE body<>'{}' AND belief_id IN (?,?)", a.ID, b.ID); n != 0 {
			t.Fatalf("%s bodies not erased: %d", label, n)
		}
		txt, err := exportText(t, f)
		if err != nil {
			t.Fatalf("%s export: %v", label, err)
		}
		if strings.Contains(txt, "secret") {
			t.Fatalf("%s export reveals derived text", label)
		}
		if !strings.Contains(txt, "stmt keep") {
			t.Fatalf("%s export lost unrelated belief", label)
		}
	}
	check("after delete")
	want := allWatermarks(t, f.s)
	for i := 0; i < 2; i++ {
		f.reopen()
		check(fmt.Sprintf("reopen %d", i))
		if got := allWatermarks(t, f.s); got != want {
			t.Fatalf("reopen moved watermarks %v -> %v", want, got)
		}
	}
	// New writes can no longer build on the quarantined chain.
	inf := bw("", 0, "late", model.StatusActive)
	inf.Basis = model.BasisInferred
	inf.Premises = []model.MemoryRef{b}
	_, err = f.s.Remember(f.ctx, owner, inf)
	is(t, err, model.ErrDeleted, "premise on quarantined belief")
	_, err = f.s.Remember(f.ctx, owner, bw("", 0, "late2", model.StatusActive, span("a/e1", 0, 3)))
	is(t, err, model.ErrDeleted, "evidence of deleted event")
}

func TestClosureBoundFailsClosed(t *testing.T) {
	f := bfx(t)
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	n := closureMaxBeliefs + 5
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%05d", i)
		if _, err := tx.Exec("INSERT INTO beliefs(id,space_id,current_revision) VALUES(?,?,1)", id, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO belief_revisions(belief_id,revision,body,status,basis,record_kind,attribution,author,recorded_at) VALUES(?,1,'{}','active','inferred','fact','unknown','x','2026-01-01T00:00:00Z')`, id); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if _, err := tx.Exec("INSERT INTO belief_premises(belief_id,revision,ord,premise_kind,premise_id,premise_revision) VALUES(?,1,0,'belief',?,1)", id, fmt.Sprintf("c%05d", i-1)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	top := model.MemoryRef{Kind: model.RefBelief, ID: fmt.Sprintf("c%05d", n-1), Revision: 1}
	// Unverifiable closure: nothing is released and nothing becomes active.
	_, err = f.s.MemoryHistory(f.ctx, owner, top.ID)
	is(t, err, model.ErrDenied, "history over bound")
	inf := bw("", 0, "deep", model.StatusActive)
	inf.Basis = model.BasisInferred
	inf.Premises = []model.MemoryRef{top}
	_, err = f.s.Remember(f.ctx, owner, inf)
	is(t, err, model.ErrDenied, "premise over bound")
	if count(t, f.s, "SELECT count(*) FROM request_receipts WHERE request_id='deep'") != 0 {
		t.Fatal("stored")
	}
	// A chain inside the bound is fine.
	shallow := model.MemoryRef{Kind: model.RefBelief, ID: "c00100", Revision: 1}
	inf.RequestID, inf.Premises = "shallow", []model.MemoryRef{shallow}
	if r := mustRemember(t, f, inf); r.Status != model.StatusActive {
		t.Fatalf("%+v", r)
	}
}

func TestLegacyWriteOnDeniedChainAndMemoryHistoryProjection(t *testing.T) {
	f := bfx(t)
	_, b, _ := chainEAB(t, f)
	h, err := f.s.MemoryHistory(f.ctx, owner, b.ID)
	if err != nil || len(h) != 1 || h[0].Kind != model.RecordFact || h[0].Status != model.StatusActive {
		t.Fatalf("projection %+v %v", h, err)
	}
	// A legacy write cannot rewrite a non-legacy belief.
	_, err = f.s.WriteMemory(f.ctx, owner, model.MemoryWrite{ID: b.ID, ExpectedRevision: 1, SpaceID: "a", Kind: "fact", Status: "active", Statement: "x", RequestID: "lw"})
	is(t, err, model.ErrInvalid, "legacy write on canonical belief")
}
