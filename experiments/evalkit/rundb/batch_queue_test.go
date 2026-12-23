package rundb

import (
	"strings"
	"testing"
	"time"

	"github.com/YegorMy/minerva/experiments/evalkit/ident"
)

func queueDB(t *testing.T, cap int64) (*DB, []AdmitIn) {
	t.Helper()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	_, err = d.EnsureStandaloneRun(RunSpec{Scope: "queue", Kind: "gists-batch", PlanSHA: ident.HashBytes([]byte("plan")), StageCapPico: cap, CallsCap: 3, Billing: BillingMetered, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Lease("queue", "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	var in []AdmitIn
	for _, letter := range []string{"a", "b", "c"} {
		id := strings.Repeat(letter, 64)
		if err = d.AddTasks([]TaskSpec{{TaskID: id, Kind: "gist", Scope: "queue", QID: id, RequestSHA: ident.HashBytes([]byte("request")), State: StateUnrun}}); err != nil {
			t.Fatal(err)
		}
		in = append(in, AdmitIn{TaskID: id, RunnerFP: "fp", ReservePico: 40, Now: time.Now()})
	}
	return d, in
}

func TestQueuedBatchAdmissionRollsBackAsOneBudgetDecision(t *testing.T) {
	d, in := queueDB(t, 70)
	if _, err := d.QueueBatch("b", "binding", in[:2]); err == nil {
		t.Fatal("over-cap batch admitted")
	}
	if calls, err := d.Calls("queue"); err != nil || calls != 0 {
		t.Fatalf("partial calls %d %v", calls, err)
	}
	if ex, err := d.Exposure("queue"); err != nil || ex.Total() != 0 {
		t.Fatalf("partial reserve %+v %v", ex, err)
	}
	tasks, err := d.Tasks("queue")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.State != StateUnrun {
			t.Fatal("partial task mutation", task.State)
		}
	}
	in[1].ReservePico = 20
	if _, err = d.QueueBatch("b", "binding", in[:2]); err != nil {
		t.Fatal(err)
	}
}

func TestQueuedBatchSurvivesRestartAndCollectReplayBooksOnce(t *testing.T) {
	d, in := queueDB(t, 100)
	queued, err := d.QueueBatch("b", "binding", in[:2])
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range queued {
		if len(a.AttemptID) != 67 || len(a.CustomID) != 64 || !ident.SHA256(a.CustomID).Valid() {
			t.Fatalf("wire binding %+v", a)
		}
	}
	dir := d.dir
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err = d.Lease("queue", "test", time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := d.RecoverRunning(time.Now()); err != nil || n != 0 {
		t.Fatalf("queued recovery %d %v", n, err)
	}
	if ex, err := d.Exposure("queue"); err != nil || ex.OpenReservePico != 80 || ex.UnknownReservePico != 0 {
		t.Fatalf("queued hold %+v %v", ex, err)
	}
	replay, err := d.QueueBatch("b", "binding", in[:2])
	if err != nil || len(replay) != 2 || replay[0] != queued[0] || replay[1] != queued[1] {
		t.Fatalf("queue replay %+v %v", replay, err)
	}
	result := FinishIn{AttemptID: queued[0].AttemptID, ClaimSeq: queued[0].ClaimSeq, Status: string(StateAccepted), OutputJSON: "{}", OutputSHA: ident.HashBytes([]byte("{}")), CostPico: 10, CostKnown: true, Now: time.Now()}
	if ok, err := d.Finish(result); err != nil || !ok {
		t.Fatal("collect", ok, err)
	}
	if ok, err := d.Finish(result); err != nil || ok {
		t.Fatal("collect replay", ok, err)
	}
	if _, err = d.Finish(FinishIn{AttemptID: queued[1].AttemptID, ClaimSeq: queued[1].ClaimSeq, Status: string(StateUnknown), Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if ex, err := d.Exposure("queue"); err != nil || ex.SettledPico != 10 || ex.UnknownReservePico != 40 || ex.OpenReservePico != 0 {
		t.Fatalf("final %+v %v", ex, err)
	}
	if calls, err := d.Calls("queue"); err != nil || calls != 2 {
		t.Fatal("new attempts on replay", calls, err)
	}
	if _, err = d.QueueBatch("b", "different", in[:2]); err == nil {
		t.Fatal("changed binding accepted")
	}
}

func TestQueuedBatchDoesNotSuppressSynchronousRecovery(t *testing.T) {
	d, in := queueDB(t, 100)
	if _, err := d.Admit(in[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.QueueBatch("b", "binding", in[1:2]); err != nil {
		t.Fatal(err)
	}
	if n, err := d.RecoverRunning(time.Now()); err != nil || n != 1 {
		t.Fatalf("sync recovery %d %v", n, err)
	}
	if ex, err := d.Exposure("queue"); err != nil || ex.OpenReservePico != 40 || ex.UnknownReservePico != 40 {
		t.Fatalf("recovery totals %+v %v", ex, err)
	}
}
