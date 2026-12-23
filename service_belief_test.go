package minerva_test

import (
	"context"
	"errors"
	"testing"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func TestServiceRememberReviseWiring(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	deny := false
	var ops []policy.Operation
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		ops = append(ops, r.Operation)
		if deny && r.Operation == policy.MemoryWrite {
			return errors.New("private reason")
		}
		return nil
	})
	s, err := minerva.Open(ctx, root, minerva.WithPolicyGate(gate))
	if err != nil {
		t.Fatal(err)
	}
	w := model.BeliefWrite{SpaceID: "sp", RequestID: "r1", Statement: "owner prefers tea", RecordKind: model.RecordPreference,
		Basis: model.BasisUnsupported, Status: model.StatusActive}
	r, err := s.Remember(ctx, owner, w)
	if err != nil || r.Replayed || r.Status != model.StatusActive {
		t.Fatalf("%+v %v", r, err)
	}
	sawWrite := false
	for _, o := range ops {
		sawWrite = sawWrite || o == policy.MemoryWrite
	}
	if !sawWrite {
		t.Fatal("MemoryWrite policy not consulted")
	}
	// Unwritable and unscoped callers are denied before storage.
	reader := model.Auth{Principal: "ro", Spaces: []string{"sp"}}
	if _, err := s.Remember(ctx, reader, w); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("read-only caller: %v", err)
	}
	cr, err := s.Revise(ctx, owner, model.ReviseRequest{SpaceID: "sp", RequestID: "rv1",
		Correction: model.CorrectionWrite{Targets: []model.MemoryRef{r.Ref}, Rejected: "tea only", Outcome: model.OutcomeRetracted},
		Writes:     []model.BeliefWrite{{ID: r.Ref.ID, ExpectedRevision: 1, Statement: "retracted", RecordKind: model.RecordPreference, Basis: model.BasisUnsupported, Status: model.StatusRetracted}}})
	if err != nil || cr.Correction.Kind != model.RefCorrection || len(cr.Resulting) != 1 {
		t.Fatalf("%+v %v", cr, err)
	}
	if _, err := s.Revise(ctx, reader, model.ReviseRequest{SpaceID: "sp", RequestID: "rv2"}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("read-only revise: %v", err)
	}
	// A host gate denial fails closed without its reason.
	deny = true
	if _, err := s.Remember(ctx, owner, w); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("gate: %v", err)
	}
	deny = false
	// Replay survives a restart.
	s.Close()
	s, err = minerva.Open(ctx, root, minerva.WithPolicyGate(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r2, err := s.Remember(ctx, owner, w); err != nil || !r2.Replayed || r2.Ref != r.Ref {
		t.Fatalf("replay after restart %+v %v", r2, err)
	}
	if cr2, err := s.Revise(ctx, owner, model.ReviseRequest{SpaceID: "sp", RequestID: "rv1",
		Correction: model.CorrectionWrite{Targets: []model.MemoryRef{r.Ref}, Rejected: "tea only", Outcome: model.OutcomeRetracted},
		Writes:     []model.BeliefWrite{{ID: r.Ref.ID, ExpectedRevision: 1, Statement: "retracted", RecordKind: model.RecordPreference, Basis: model.BasisUnsupported, Status: model.StatusRetracted}}}); err != nil || !cr2.Replayed || cr2.Correction != cr.Correction {
		t.Fatalf("revise replay after restart %+v %v", cr2, err)
	}
}

func TestServiceReadPathWiring(t *testing.T) {
	ctx := context.Background()
	var ops []string
	deny := false
	gate := policy.GateFunc(func(_ context.Context, r policy.Request) error {
		ops = append(ops, string(r.Operation))
		if deny && r.Operation == policy.MemoryHistory {
			return errors.New("private reason")
		}
		return nil
	})
	s, err := minerva.Open(ctx, t.TempDir(), minerva.WithPolicyGate(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := model.BeliefWrite{SpaceID: "sp", RequestID: "r1", Statement: "owner prefers tea", RecordKind: model.RecordPreference,
		Basis: model.BasisUnsupported, Status: model.StatusActive}
	r, err := s.Remember(ctx, owner, w)
	if err != nil {
		t.Fatal(err)
	}
	ops = nil
	v, err := s.OpenMemory(ctx, owner, r.Ref)
	if err != nil || v.Freshness != model.FreshnessCurrent || v.Belief == nil || v.Belief.Statement != "owner prefers tea" || v.CanDrillDown {
		t.Fatalf("%+v %v", v, err)
	}
	h, err := s.BeliefHistory(ctx, owner, r.Ref.ID)
	if err != nil || len(h) != 1 {
		t.Fatalf("%+v %v", h, err)
	}
	ev, err := s.Evidence(ctx, owner, model.EvidenceRequest{Ref: r.Ref})
	if err != nil || len(ev.Items) != 0 || ev.Truncated {
		t.Fatalf("%+v %v", ev, err)
	}
	n := 0
	for _, o := range ops {
		if o == string(policy.MemoryHistory) {
			n++
		}
	}
	if n < 3 {
		t.Fatalf("MemoryHistory consulted %d times: %v", n, ops)
	}
	// Space scope and gate are enforced, the gate's reason never leaks.
	if _, err := s.OpenMemory(ctx, model.Auth{Principal: "far", Spaces: []string{"other"}}, r.Ref); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("foreign space: %v", err)
	}
	reader := model.Auth{Principal: "ro", Spaces: []string{"sp"}}
	if v, err := s.OpenMemory(ctx, reader, r.Ref); err != nil || v.Belief == nil {
		t.Fatalf("read-only reader: %v", err)
	}
	deny = true
	if v, err := s.OpenMemory(ctx, owner, r.Ref); !errors.Is(err, model.ErrDenied) || v.Belief != nil {
		t.Fatalf("gate: %v", err)
	}
	if _, err := s.BeliefHistory(ctx, owner, r.Ref.ID); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("gate history: %v", err)
	}
	if _, err := s.Evidence(ctx, owner, model.EvidenceRequest{Ref: r.Ref}); !errors.Is(err, model.ErrDenied) {
		t.Fatalf("gate evidence: %v", err)
	}
}
