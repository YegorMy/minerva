package pilotrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aluna/minerva/experiments/e1/artifact"
	"aluna/minerva/runner"
)

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func jline(t *testing.T, r jrec) []byte {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func TestJournalMiddleCorruptionFailsClosedAndKeepsEvidence(t *testing.T) {
	dir := t.TempDir()
	var b []byte
	b = append(b, jline(t, jrec{Type: "started", Task: "t", Attempt: 1, AttemptID: "a", Identity: "i"})...)
	b = append(b, "garbage\n"...)
	b = append(b, jline(t, jrec{Type: "finished", Task: "t", Attempt: 1, AttemptID: "a", Status: "ok", Accepted: true})...)
	p := filepath.Join(dir, journalName)
	writeFile(t, p, b)
	if _, err := OpenJournal(dir); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("expected corruption refusal, got %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(b) {
		t.Fatal("refusal must not mutate the journal")
	}
	if _, err := ReadTasks(dir); err == nil {
		t.Fatal("read-only replay must also refuse corruption")
	}
}

func TestJournalInvalidTransitionsRefused(t *testing.T) {
	cases := map[string][]jrec{
		"finished without start": {{Type: "finished", Task: "t", Attempt: 1}},
		"duplicate finish": {{Type: "started", Task: "t", Attempt: 1, AttemptID: "a"}, {Type: "finished", Task: "t", Attempt: 1, AttemptID: "a"},
			{Type: "finished", Task: "t", Attempt: 1, AttemptID: "a"}},
		"wrong attempt id":    {{Type: "started", Task: "t", Attempt: 1, AttemptID: "a"}, {Type: "finished", Task: "t", Attempt: 1, AttemptID: "b"}},
		"attempt gap":         {{Type: "started", Task: "t", Attempt: 2, AttemptID: "a"}},
		"unknown type":        {{Type: "weird", Task: "t"}},
		"start while running": {{Type: "started", Task: "t", Attempt: 1, AttemptID: "a"}, {Type: "started", Task: "t", Attempt: 2, AttemptID: "b"}},
	}
	for name, recs := range cases {
		dir := t.TempDir()
		var b []byte
		for _, r := range recs {
			b = append(b, jline(t, r)...)
		}
		writeFile(t, filepath.Join(dir, journalName), b)
		if j, err := OpenJournal(dir); err == nil {
			j.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestJournalUnterminatedFinalRecordSurvives(t *testing.T) {
	dir := t.TempDir()
	b := jline(t, jrec{Type: "stop", Task: "old", Reason: StopReasonBudget})
	writeFile(t, filepath.Join(dir, journalName), b[:len(b)-1])
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.append(jrec{Type: "stop", Task: "new", Reason: StopReasonBudget}); err != nil {
		t.Fatal(err)
	}
	j.Close()
	v, err := ReadTasks(dir)
	if err != nil || v["old"] == nil || v["new"] == nil {
		t.Fatalf("records lost: %v %v", v, err)
	}
}

func TestJournalTornFinalLineIsDropped(t *testing.T) {
	dir := t.TempDir()
	b := jline(t, jrec{Type: "stop", Task: "old", Reason: StopReasonBudget})
	writeFile(t, filepath.Join(dir, journalName), append(b, `{"type":"stop","ta`...))
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if !j.Torn || j.Task("old") == nil {
		t.Fatal("torn tail must be dropped and earlier records kept")
	}
}

func orphanExec(e *Env, be runner.Backend, dir string) *Exec {
	return &Exec{Stage: "answer", RunID: "run", Dir: dir, Backend: be, Ledger: e.Ledger, Workers: 1, Timeout: time.Second,
		Provider: "openai", Model: "m", Price: e.Price, PriceSHA: e.PriceSHA, PriceKey: "openai/gpt-6-luna", Ceiling: artifact.MustMoney("100"), MaxCalls: 10}
}

func orphanTask() CallTask {
	return CallTask{ID: "task", Identity: "identity", MaxAttempts: 3, RetryNonOK: true,
		Req:    runner.Request{Instructions: "i", Input: "x", Schema: []byte(`{"type":"object"}`), Limits: runner.Limits{MaxInputBytes: runner.DefaultMaxInputBytes, MaxOutputBytes: 4096, MaxOutputTokens: 16000}},
		Accept: func(runner.Result) bool { return true }}
}

// Crash between the ledger reservation and the journal record, metered and subscription.
func TestOrphanReservationIsConsumedAsUnknownMeteredAndSubscription(t *testing.T) {
	for _, sub := range []bool{false, true} {
		e, luna, haiku := testEnv(t)
		be := luna
		if sub {
			be = haiku
		}
		ex := orphanExec(e, be, filepath.Join(e.RunRoot, "orphan"))
		task := orphanTask()
		aid, _ := attemptID(task.ID, 1)
		rid, _ := artifact.ReservationID(ex.RunID, aid)
		res := artifact.Reservation{ReservationID: rid, Stage: ex.Stage, Provider: ex.Provider, Model: ex.Model, RunID: ex.RunID, AttemptID: aid, Amount: artifact.MustMoney("0.01")}
		var err error
		if sub {
			err = e.Ledger.StartSubscriptionCall(res, 10)
		} else {
			err = e.Ledger.Reserve(res, ex.Ceiling)
		}
		if err != nil {
			t.Fatal(err)
		}
		j, err := OpenJournal(ex.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = ex.Run(context.Background(), j, []CallTask{task}); err != nil {
			t.Fatalf("sub=%v: %v", sub, err)
		}
		v := j.Task("task")
		j.Close()
		if len(v.Attempts) != 2 || v.Attempts[0].Status != runner.StatusUnknown || !v.Attempts[1].Accepted {
			t.Fatalf("sub=%v: attempt 1 must be a consumed unknown, attempt 2 the retry: %+v", sub, v.Attempts)
		}
		if be.Calls() != 1 {
			t.Fatalf("sub=%v: exactly one backend call expected, got %d", sub, be.Calls())
		}
		tot, _ := e.Ledger.Totals()
		if !sub && tot.UsedID(rid) == false {
			t.Fatal("the orphan reservation must stay in the ledger")
		}
	}
}

// Crash after the durable intent. Before the reservation (no used id in the ledger) no provider
// call was possible: the intent is voided without consuming a call or an attempt. After the
// reservation (used id) the attempt stays a consumed unknown. Metered and subscription paths.
func TestIntentCrashReconciledWithLedger(t *testing.T) {
	for _, sub := range []bool{false, true} {
		for _, reserved := range []bool{false, true} {
			e, luna, haiku := testEnv(t)
			be := luna
			if sub {
				be = haiku
			}
			ex := orphanExec(e, be, filepath.Join(e.RunRoot, "intent"))
			task := orphanTask()
			aid, _ := attemptID(task.ID, 1)
			rid, _ := artifact.ReservationID(ex.RunID, aid)
			os.MkdirAll(ex.Dir, 0o755)
			writeFile(t, filepath.Join(ex.Dir, journalName), jline(t, jrec{Type: "intent", Task: task.ID, Attempt: 1, AttemptID: aid, Identity: task.Identity}))
			if reserved {
				res := artifact.Reservation{ReservationID: rid, Stage: ex.Stage, Provider: ex.Provider, Model: ex.Model, RunID: ex.RunID, AttemptID: aid, Amount: artifact.MustMoney("0.01")}
				var err error
				if sub {
					err = e.Ledger.StartSubscriptionCall(res, 10)
				} else {
					err = e.Ledger.Reserve(res, ex.Ceiling)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			j, err := OpenJournal(ex.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if v := j.Task(task.ID); v == nil || len(v.Attempts) != 0 {
				t.Fatalf("sub=%v reserved=%v: a bare intent must not look like an attempt: %+v", sub, reserved, v)
			}
			if _, err = ex.Run(context.Background(), j, []CallTask{task}); err != nil {
				t.Fatal(err)
			}
			v := j.Task(task.ID)
			j.Close()
			if !reserved {
				if len(v.Attempts) != 1 || !v.Attempts[0].Accepted || be.Calls() != 1 {
					t.Fatalf("sub=%v: void intent must not consume an attempt: %+v calls=%d", sub, v.Attempts, be.Calls())
				}
				continue
			}
			if len(v.Attempts) != 2 || v.Attempts[0].Status != runner.StatusUnknown || !v.Attempts[1].Accepted || be.Calls() != 1 {
				t.Fatalf("sub=%v: reserved intent must be a consumed unknown then a retry: %+v", sub, v.Attempts)
			}
		}
	}
}

// ReadTasks of an unreconciled bare intent shows no attempt.
func TestReadTasksHidesBareIntent(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, journalName), jline(t, jrec{Type: "intent", Task: "t", Attempt: 1, AttemptID: "a", Identity: "i"}))
	v, err := ReadTasks(dir)
	if err != nil || len(v["t"].Attempts) != 0 {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestBudgetStopVoidsIntent(t *testing.T) {
	e, luna, _ := testEnv(t)
	ex := orphanExec(e, luna, filepath.Join(e.RunRoot, "stop"))
	ex.Ceiling = artifact.MustMoney("0.0000001")
	j, err := OpenJournal(ex.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rep, err := ex.Run(context.Background(), j, []CallTask{orphanTask()})
	if err != nil || !rep.Stopped || rep.StopReason != StopReasonBudget || luna.Calls() != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if v := j.Task("task"); len(v.Attempts) != 0 || v.Stop != StopReasonBudget {
		t.Fatalf("a stop without a call must not consume an attempt: %+v", v)
	}
}
