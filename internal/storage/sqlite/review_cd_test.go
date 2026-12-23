package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

// R1: a closed belief yields Evidence markers only, also after reopen.
func TestEvidenceDoesNotReadThroughQuarantinedHead(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "old", model.StatusActive, span("a/e1", 0, 10)))
	b := mustRemember(t, f, bw(a.Ref.ID, 1, "new", model.StatusActive, span("a/e2", 0, 10)))
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		v, err := f.s.OpenMemory(f.ctx, owner, b.Ref)
		if err != nil || v.Freshness != model.FreshnessUnavailable || v.Belief != nil {
			t.Fatalf("fixture: %+v %v", v, err)
		}
		r, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: b.Ref})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Items) == 0 {
			t.Fatal("expected markers")
		}
		for _, it := range r.Items {
			if it.Quote != "" || it.Actor != "" || it.OccurredAt != nil || it.ConversationID != "" || it.ContextID != "" || it.Provider != "" || it.Unavailable != "deleted" {
				t.Errorf("round %d: closed belief yields live content: %+v", i, it)
			}
		}
		f.reopen()
	}
}

// R2: a missing exact revision (the ID/head row remains) is never current and releases no text.
func TestMissingExactRevisionIsUnavailable(t *testing.T) {
	for _, kind := range []string{"event_revision", "premise_revision"} {
		t.Run(kind, func(t *testing.T) {
			f := bfx(t)
			a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, span("a/e1", 0, 10)))
			ref, wantReason := a.Ref, model.ReasonRootUnavailable
			if kind == "event_revision" {
				if _, err := f.s.db.Exec("DELETE FROM occurrences WHERE event_id='a/e1' AND revision=1"); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec("DELETE FROM event_revisions WHERE event_id='a/e1' AND revision=1"); err != nil {
					t.Fatal(err)
				}
			} else {
				ref, wantReason = mustRemember(t, f, inferred("b", a.Ref)).Ref, model.ReasonPremiseUnavailable
				if _, err := f.s.db.Exec("DELETE FROM belief_evidence WHERE belief_id=? AND revision=1", a.Ref.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec("DELETE FROM belief_revisions WHERE belief_id=? AND revision=1", a.Ref.ID); err != nil {
					t.Fatal(err)
				}
			}
			v, err := f.s.OpenMemory(f.ctx, owner, ref)
			if err != nil {
				t.Fatal(err)
			}
			if v.Freshness != model.FreshnessUnavailable || v.Belief != nil {
				t.Errorf("open releases: %+v", v)
			}
			c, err := f.s.FilterCurrentMemory(f.ctx, owner, "a", []model.MemoryRef{ref})
			if err != nil {
				t.Fatal(err)
			}
			if c[0].Freshness != model.FreshnessUnavailable || c[0].Reason != wantReason {
				t.Errorf("filter: %+v want reason %s", c[0], wantReason)
			}
			h, err := f.s.BeliefHistory(f.ctx, owner, ref.ID)
			if !errors.Is(err, model.ErrDeleted) || len(h) > 0 {
				t.Errorf("history released %d rows, err=%v", len(h), err)
			}
			batch, err := f.s.ScanBeliefs(f.ctx, owner, "a", model.BeliefCursor{}, model.ScanLimits{MaxItems: 100, MaxBytes: 1 << 20})
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range batch.Items {
				if it.Ref == ref && it.Belief != nil {
					t.Error("scan releases the belief")
				}
			}
			if ev, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: ref}); err == nil {
				for _, it := range ev.Items {
					if it.Quote != "" || it.Actor != "" {
						t.Errorf("evidence releases text: %+v", it)
					}
				}
			}
		})
	}
}

// R3: Evidence supports beliefs only, so a correction is never advertised as drillable.
func TestCorrectionIsNotDrillable(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, span("a/e1", 0, 10)))
	c, err := f.s.Revise(f.ctx, owner, narrowRequest(a.Ref, "corr", span("a/e1", 0, 10)))
	if err != nil {
		t.Fatal(err)
	}
	v, err := f.s.OpenMemory(f.ctx, owner, c.Correction)
	if err != nil {
		t.Fatal(err)
	}
	if v.CanDrillDown {
		t.Error("correction advertises drill-down")
	}
	if _, err := f.s.Evidence(f.ctx, owner, model.EvidenceRequest{Ref: c.Correction}); !errors.Is(err, model.ErrInvalid) {
		t.Errorf("evidence of a correction: %v", err)
	}
}

// C1: denied wins over deleted in History exactly as in Open.
func TestHistorySharesDeniedBeforeDeleted(t *testing.T) {
	f := bfx(t)
	a := mustRemember(t, f, bw("", 0, "a", model.StatusActive, span("a/e1", 0, 10)))
	if _, err := f.s.DeleteArtifact(f.ctx, owner, "art1"); err != nil {
		t.Fatal(err)
	}
	f.reopenGate(policy.GateFunc(func(_ context.Context, r policy.Request) error {
		if r.Operation == policy.SourceRead && r.ObjectID == "a/e1" {
			return errors.New("deny source")
		}
		return nil
	}))
	if _, err := f.s.OpenMemory(f.ctx, owner, a.Ref); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("Open: %v", err)
	}
	if _, err := f.s.BeliefHistory(f.ctx, owner, a.Ref.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("History: %v", err)
	}
}
