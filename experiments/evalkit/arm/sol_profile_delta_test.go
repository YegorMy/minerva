package arm_test

import (
	"errors"
	"testing"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armtest"
)

func solExecProfile(w *armtest.World, profile string) *arm.Exec {
	return arm.NewExecutor(arm.ExecConfig{Journal: w.Journal, Admission: w.Adm, Model: w.Model, Tools: w.Tools,
		ProfileID: profile, SpecDigest: "digest-1", ParseCitations: armtest.ParseCited})
}

func TestSolProfileDriftBeforeFirstModel(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, &armtest.Crasher{Point: "tools.after_dispatch"})
	_, err := solExecProfile(w, "profile-original").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if !errors.Is(err, armtest.ErrCrash) {
		t.Fatalf("want crash, got %v", err)
	}
	before := len(w.Tools.Dispatched)
	got, err := solExecProfile(w, "profile-changed").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != arm.OutcomeDrift || w.Model.Paid != 0 || len(w.Tools.Dispatched) != before {
		t.Fatalf("changed profile accepted: code=%s paid=%d extra tools=%d", got.Code, w.Model.Paid, len(w.Tools.Dispatched)-before)
	}
}

func TestSolTerminalProfileDrift(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), 0, nil)
	before, err := solExecProfile(w, "profile-original").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil || before.Code != arm.OutcomeBudgetBlocked {
		t.Fatalf("setup %s %v", before.Code, err)
	}
	got, err := solExecProfile(w, "profile-changed").Run(ctx, &armtest.ScriptedAgent{ArmSpec: s}, taskFor(s), input())
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != arm.OutcomeDrift {
		t.Fatalf("changed profile terminal=%s, want drift", got.Code)
	}
}
