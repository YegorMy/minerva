package arm_test

import (
	"errors"
	"testing"

	"aluna/minerva/experiments/evalkit/arm"
	"aluna/minerva/experiments/evalkit/arm/armtest"
)

type solStopAfterBootstrap struct{ *armtest.ScriptedAgent }

func (a *solStopAfterBootstrap) Advance(s arm.State, o arm.Observation) (arm.State, arm.Decision, error) {
	return s, arm.Stop{Code: arm.OutcomeProtocolError}, nil
}

func TestSolChangedSpecCannotPoisonCommittedTask(t *testing.T) {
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

func TestSolChangedSpecBeforeFirstCommit(t *testing.T) {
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

func TestSolReplayChecksPayloadDigest(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	if got := run(t, w, s); got.Code != arm.OutcomeFinal {
		t.Fatal(got.Code)
	}
	recs := w.Journal.Records(taskFor(s))
	recs[3].Model.Payload = []byte(`{"op":"final","answer":"changed","cited":["h1"]}`)
	got := run(t, w, s)
	if got.Code != arm.OutcomeDrift {
		t.Fatalf("corrupted model bytes accepted: outcome=%s answer=%s", got.Code, got.Final.Answer)
	}
}

func TestSolReplayBindsExactTargets(t *testing.T) {
	s := spec(6, 1, 100, 1000, 100, true)
	w := newWorld(baseScript(), -1, nil)
	orig := run(t, w, s)
	if orig.Code != arm.OutcomeFinal {
		t.Fatal(orig.Code)
	}
	recs := w.Journal.Records(taskFor(s))
	recs[0].Targets[0].Span.EventID = "different-source-event"
	got := run(t, w, s)
	if got.Code != arm.OutcomeDrift {
		t.Fatalf("changed exact target accepted: outcome=%s, sameTranscript=%v", got.Code, got.TranscriptSHA256 == orig.TranscriptSHA256)
	}
}

func TestSolAttemptIDsSeparateTasks(t *testing.T) {
	s1 := spec(2, 0, 100, 1000, 0, false)
	s2 := s1
	s1.ID, s2.ID = "c", "b/c"
	k1 := arm.TaskKey{CaseID: "a/b", Cell: "c"}
	k2 := arm.TaskKey{CaseID: "a", Cell: "b/c"}
	if !k1.Valid() || !k2.Valid() {
		t.Fatal("test keys must be valid")
	}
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
