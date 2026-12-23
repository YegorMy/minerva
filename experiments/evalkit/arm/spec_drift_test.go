package arm_test

import (
	"errors"
	"testing"

	"github.com/YegorMy/minerva/experiments/evalkit/arm"
	"github.com/YegorMy/minerva/experiments/evalkit/arm/armtest"
)

// Regression probes from the Sol reviews that guard money and fair results: a changed
// configuration never damages or continues a task, and two tasks never share an
// attempt id.

type solStopAfterBootstrap struct{ *armtest.ScriptedAgent }

func (a *solStopAfterBootstrap) Advance(s arm.State, o arm.Observation) (arm.State, arm.Decision, error) {
	return s, arm.Stop{Code: arm.OutcomeProtocolError}, nil
}

func TestChangedSpecCannotPoisonCommittedTask(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	if got := run(t, w, s); got.Code != arm.OutcomeFinal {
		t.Fatal(got.Code)
	}
	changed := &solStopAfterBootstrap{&armtest.ScriptedAgent{ArmSpec: s}}
	got, err := w.Executor("digest-changed").Run(ctx, changed, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	recovered := run(t, w, s)
	if got.Code != arm.OutcomeDrift || recovered.Code != arm.OutcomeFinal {
		t.Fatalf("wrong-config outcome=%s; original-config rerun=%s (want drift; final)", got.Code, recovered.Code)
	}
}

func TestChangedSpecBeforeFirstCommit(t *testing.T) {
	s := spec(2, 0, 100, 1000, 0, false)
	w := newWorld(map[int][]arm.CallResult{0: {finalP()}}, -1, &armtest.Crasher{Point: "admission.after_admit"})
	_, err := w.Executor("digest-original").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if !errors.Is(err, armtest.ErrCrash) {
		t.Fatalf("want crash, got %v", err)
	}
	s.Limits.MaxDecisions++
	got, err := w.Executor("digest-changed").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != arm.OutcomeDrift || w.Model.Paid != 0 {
		t.Fatalf("resume outcome=%s, paid=%d (want drift before payment)", got.Code, w.Model.Paid)
	}
}

func TestAttemptIDsSeparateTasks(t *testing.T) {
	s1 := spec(2, 0, 100, 1000, 0, false)
	s2 := s1
	s1.ID, s2.ID = "c", "b/c"
	k1 := arm.TaskKey{CaseID: "a/b", Cell: "c"}
	k2 := arm.TaskKey{CaseID: "a", Cell: "b/c"}
	in1, in2 := input(), input()
	in1.CaseID, in2.CaseID, in2.Question = k1.CaseID, k2.CaseID, "different question"
	w := newWorld(map[int][]arm.CallResult{0: {finalP()}}, -1, nil)
	for _, x := range []struct {
		s  arm.ArmSpec
		k  arm.TaskKey
		in arm.CaseInput
	}{{s1, k1, in1}, {s2, k2, in2}} {
		got, err := w.Executor("digest-"+string(x.s.ID)).Run(ctx, &armtest.ScriptedAgent{ArmSpec: x.s}, x.k, x.in)
		if err != nil || got.Code != arm.OutcomeFinal {
			t.Fatalf("run outcome=%s, err=%v", got.Code, err)
		}
	}
	if w.Model.Paid != 2 {
		t.Fatalf("two valid tasks share one call: id1=%q id2=%q paid=%d", (arm.AttemptRef{Task: k1}).ID(), (arm.AttemptRef{Task: k2}).ID(), w.Model.Paid)
	}
}

func execWithProfile(w *armtest.World, profile string) *arm.Exec {
	return arm.NewExecutor(arm.ExecConfig{Journal: w.Journal, Admission: w.Adm, Model: w.Model, Tools: w.Tools,
		ProfileID: profile, SpecDigest: "digest-1", ParseCitations: armtest.ParseCited})
}

func TestProfileDriftBeforeFirstModel(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, &armtest.Crasher{Point: "tools.after_dispatch"})
	_, err := execWithProfile(w, "profile-original").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if !errors.Is(err, armtest.ErrCrash) {
		t.Fatalf("want crash, got %v", err)
	}
	before := len(w.Tools.Dispatched)
	got, err := execWithProfile(w, "profile-changed").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != arm.OutcomeDrift || w.Model.Paid != 0 || len(w.Tools.Dispatched) != before {
		t.Fatalf("changed profile accepted: code=%s paid=%d extra tools=%d", got.Code, w.Model.Paid, len(w.Tools.Dispatched)-before)
	}
}

func TestTerminalProfileDrift(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), 0, nil)
	before, err := execWithProfile(w, "profile-original").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil || before.Code != arm.OutcomeBudgetBlocked {
		t.Fatalf("setup %s %v", before.Code, err)
	}
	got, err := execWithProfile(w, "profile-changed").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != arm.OutcomeDrift {
		t.Fatalf("changed profile terminal=%s, want drift", got.Code)
	}
}
