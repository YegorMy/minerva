package minerva_test

import (
	"context"
	"errors"
	"testing"

	"aluna/minerva"
	"aluna/minerva/model"
	"aluna/minerva/policy"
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
