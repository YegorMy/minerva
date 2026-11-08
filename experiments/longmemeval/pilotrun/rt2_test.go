package pilotrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aluna/minerva/experiments/longmemeval"
	"aluna/minerva/experiments/longmemeval/pilot"
	"aluna/minerva/runner"
)

func TestPublicLocatorNeedsNoPrivateMap(t *testing.T) {
	src := testCaseInputs("c").Sources
	src.NamespaceID = "ns_x"
	src.Sessions[0].ID = "sess_x"
	src.Sessions[0].Turns = append(src.Sessions[0].Turns, longmemeval.SourceTurn{Ordinal: 2, Role: "user", Content: ""})
	loc := PublicLocator(src)
	if len(loc) != 2 || loc[longmemeval.EventID("ns_x", "sess_x", 1)] != (EventLoc{0, 1}) {
		t.Fatalf("%+v", loc) // the empty turn has no event
	}
}

func TestPrivateAndQuestionRowsRejectDuplicates(t *testing.T) {
	row := `{"schema":"lme-private/1","case_id":"c1","original_question_id":"o1","question_type":"t","answer":"x"}`
	if _, err := ParsePrivate([]byte(row + "\n" + row + "\n")); err == nil {
		t.Error("duplicate private row accepted")
	}
	if _, err := ParsePrivate([]byte(row + "\n" + strings.Replace(row, `"c1"`, `"c2"`, 1) + "\n")); err == nil {
		t.Error("duplicate original id accepted")
	}
	q := `{"schema":"lme-questions/1","case_id":"c1","question":"q"}`
	if _, err := ParseQuestions([]byte(q + "\n" + q + "\n")); err == nil {
		t.Error("duplicate question row accepted")
	}
}

func TestRetrievalResumeIsProvenAgainstLiveInputs(t *testing.T) {
	ctx := context.Background()
	e, _, _ := testEnv(t)
	c := pilot.Cell{Representation: pilot.Raw}
	if _, _, err := e.RetrieveCell(ctx, c); err != nil {
		t.Fatal(err)
	}
	ranked := e.Ranker.(*fakeRanker).calls.Load()
	// valid resume: no new ranking, no error
	e.verified = nil
	if done, _, err := e.RetrieveCell(ctx, c); err != nil || done != len(e.Cases) {
		t.Fatalf("valid resume: %d %v", done, err)
	}
	if e.Ranker.(*fakeRanker).calls.Load() != ranked {
		t.Fatal("resume re-ranked a stored record")
	}
	key := c.Key(e.Cases[0], 0)
	good, err := e.store().Load(key)
	if err != nil {
		t.Fatal(err)
	}
	save := func(r RetrievalRecord) {
		b, _ := json.Marshal(r)
		if err := os.WriteFile(e.store().path(key), b, 0o600); err != nil {
			t.Fatal(err)
		}
		e.verified = nil
	}

	// payload edited but digest/refs left: refused by the store
	bad := *good
	bad.Payload = `{"memory":[]}`
	save(bad)
	if _, err := e.store().Load(key); err == nil {
		t.Error("payload not matching its digest accepted")
	}
	// payload and digest rewritten consistently with a unit that is not in the live export
	fake := `{"memory":[{"sources_at":[],"text":"forged","sources":[{"event_id":"ev1","revision":1,"part_index":0,"utf8_start":0,"utf8_end":5}]}]}`
	forged := *good
	forged.Payload, forged.PayloadSHA256, forged.PayloadBytes, forged.PackedUnits = fake, sha([]byte(fake)), len(fake), 1
	forged.Refs = good.Refs[:1]
	save(forged)
	if _, _, err := e.RetrieveCell(ctx, c); err == nil || !strings.Contains(err.Error(), "not a live unit") {
		t.Errorf("forged consistent record: %v", err)
	}
	// a stale identity (another question) is refused without any call
	save(*good)
	ci := e.CaseIn[e.Cases[0]]
	ci.Question.Question = "A different question?"
	e.CaseIn[e.Cases[0]] = ci
	if _, _, err := e.RetrieveCell(ctx, c); err == nil || !strings.Contains(err.Error(), "differs from the live inputs") {
		t.Errorf("changed question: %v", err)
	}
	if _, err := e.AnswerCell(ctx, c); err == nil {
		t.Error("answering used a stale retrieval")
	}
}

func TestDanglingAnswerIsUnknownNeverUnrun(t *testing.T) {
	k := pilot.Cell{Representation: pilot.Raw}.Key("c", 0)
	row := AnswerRowOf(k, &TaskView{ID: "t", Attempts: []AttemptView{{N: 1, Ref: "a"}}}, nil, 3)
	if row.State != pilot.StateUnknown {
		t.Fatalf("%s", row.State)
	}
}

func TestDevMeasurementsDoNotCountRejectedProtocolAsOK(t *testing.T) {
	e, be, _ := testEnv(t)
	e.Dev, e.Cases = true, []string{pilot.DevCaseID}
	e.CaseIn[pilot.DevCaseID] = testCaseInputs(pilot.DevCaseID)
	e.Private[pilot.DevCaseID] = PrivateInfo{Type: pilot.TypeSingleSessionUser, Gold: "Rex"}
	be.fn = func(int, runner.Request) runner.Completion {
		return runner.Completion{Status: runner.StatusOK, Usage: okUsage(), Content: []byte(`{"answer":"uncited","abstained":false,"citations":[]}`)}
	}
	if err := e.cellAnswers(context.Background(), pilot.Cell{Representation: pilot.Raw}); err != nil {
		t.Fatal(err)
	}
	ms, err := e.DevMeasurements()
	if err != nil || len(ms) != 3 {
		t.Fatalf("%d %v", len(ms), err)
	}
	for _, m := range ms {
		if m.State == pilot.StateOk || !m.UsageKnown {
			t.Fatalf("%+v", m)
		}
	}
}

func TestReportSurfacesDamagedEvidenceInsteadOfSwallowingIt(t *testing.T) {
	e, _, _ := testEnv(t)
	runAllCells(t, e)
	if _, err := e.RunJudge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildReport(); err != nil {
		t.Fatalf("a complete valid run must report: %v", err)
	}
	// damaged judge journal (corruption in the middle)
	jp := filepath.Join(e.judgeDir(), journalName)
	orig, _ := os.ReadFile(jp)
	lines := strings.SplitAfter(string(orig), "\n")
	bad := lines[0] + "garbage\n" + strings.Join(lines[1:], "")
	if err := os.WriteFile(jp, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildReport(); err == nil {
		t.Error("a damaged judge journal produced a report")
	}
	if err := os.WriteFile(jp, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	// damaged ledger
	if err := os.WriteFile(e.Ledger.Path, []byte("not a ledger row\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildReport(); err == nil {
		t.Error("a damaged ledger produced a cost report")
	}
}

func TestZeroCallJudgeStopKeepsAStableIdentity(t *testing.T) {
	e, _, haiku := testEnv(t)
	if err := e.cellAnswers(context.Background(), pilot.Cell{Representation: pilot.Raw}); err != nil {
		t.Fatal(err)
	}
	e.M.Judge.MaxCalls, e.M.Judge.Concurrency = 1, 1 // the call cap stops the second task before any call
	rep, err := e.RunJudge(context.Background())
	if err != nil || !rep.Stopped || haiku.Calls() != 1 {
		t.Fatalf("%+v %d %v", rep, haiku.Calls(), err)
	}
	views, err := ReadTasks(e.judgeDir())
	if err != nil {
		t.Fatal(err)
	}
	stopped := 0
	for id, v := range views {
		if v.Identity == "" {
			t.Fatalf("%s has no identity: %+v", id, v)
		}
		if len(v.Attempts) == 0 && v.Stop != "" {
			stopped++
		}
	}
	if stopped != 1 {
		t.Fatalf("want one zero-call stop, got %d", stopped)
	}
}
